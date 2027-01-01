// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/httpapi/handlers"
	"github.com/holzcloud/holzkube-manager/internal/imagefactory"
	"github.com/holzcloud/holzkube-manager/internal/k8srelease"
	"github.com/holzcloud/holzkube-manager/internal/kube"
	"github.com/holzcloud/holzkube-manager/internal/talos"
)

// This file is the composition guard for the probe budget: "(max sequential
// upstream calls per route) x (client timeout) + slack < writeTimeout, as a
// table over routes". Its absence is what let 2 x 30 == 60 ship -- writeTimeout
// was reasoned about argon2id and the login rate limiter (main.go:33-42) and
// never about the upstream budgets the Factory routes consume, and nothing
// anywhere multiplied the two numbers together.
//
// It lives in package main because writeTimeout is an unexported constant here.
// A guard that re-declares the number it is guarding guards nothing: it would
// keep passing while the real constant moved underneath it. It imports
// internal/imagefactory for the three client budgets and
// internal/httpapi/handlers for the two route budgets for the same reason, and
// it restates none of their values.
//
// # What changed, and why the old expression is gone
//
// The retired assertion was one call count multiplied by one constant:
//
//	worst := time.Duration(row.calls)*imagefactory.DefaultTimeout + budgetSlack
//	if worst < writeTimeout { ... }
//
// It was right while there was one client constant and no route declared a
// deadline: the sum of a route's per-call budgets *was* the route's worst case,
// so comparing it against the response budget was comparing the right two
// numbers. Both halves of that stopped being true. There are now three client
// constants -- DefaultTimeout, ProbeTimeout and ManifestTimeout -- so a product
// cannot express a route's sum; and both Factory routes now declare a shared
// deadline of their own, so the deadline is the worst case and the sum only
// says whether the deadline clips it. Keeping the old comparison would fail a
// correctly bounded route, and satisfying it would mean inflating writeTimeout
// to a number no route can reach. It is not weakened here; it is replaced by
// R1, which compares the thing that is now the worst case.
//
// # The rule, in five assertions with five failing directions
//
// sum is the total of a row's declared upstream call budgets; maxCall is the
// largest of them.
//
//   - R0, declaration. A row with at least one declared upstream call must
//     declare a non-zero routeDeadline; a row with none must declare a zero one.
//   - R1, the response-budget composition. routeDeadline + budgetSlack <
//     writeTimeout, vacuously true at a zero deadline. This is the 2 x 30 == 60
//     shape, stated once.
//   - R2, no constant is a fiction. routeDeadline >= maxCall, vacuously true
//     with no calls. A route whose ceiling is shorter than one of its own
//     calls' budgets makes that call's constant a number that never applies.
//   - R3, the verdict ratchet. The computed verdict is withinBudget exactly
//     when R1 and R2 both hold. Compared against the declared one and failing
//     in both directions: a row that becomes over budget goes red, and a row
//     still declared over budget after it has been fixed goes red.
//   - R4, the clipping ratchet. The computed clipping is clipped exactly when
//     sum > routeDeadline. Compared against the declared one, failing in both
//     directions. Clipping is not a failure: it is a declared, argued property
//     of a route whose callees could together ask for more than the route will
//     give them.
//
// A knownOverBudget row is a deferred defect, not a permission, and it must
// name the work that owns the fix. Whoever lands that fix has to come back
// here and flip the row rather than leave a stale claim behind. Both Factory
// rows were once knownOverBudget, and were flipped when their fix landed.

// budgetVerdict is whether a route's declared ceiling fits inside the server's
// response budget with room for the route's own work.
type budgetVerdict string

const (
	withinBudget    budgetVerdict = "within budget"
	knownOverBudget budgetVerdict = "known over budget"
)

// clippingVerdict is whether a route's shared deadline is shorter than the sum
// of the per-call budgets its callees could ask for.
//
// It is declared data rather than a doc comment because a claim in the table
// can go stale and go red, and prose nobody re-reads cannot.
type clippingVerdict string

const (
	uncut   clippingVerdict = "uncut"
	clipped clippingVerdict = "clipped"
)

// budgetSlack is the headroom the composition must clear the response budget
// by. It exists because a route has to do its own work -- decode, load the
// record, assemble four URLs, encode -- and then write the response, all inside
// writeTimeout and all after the last upstream call returns. A composition that
// merely ties the budget has none of that left, which is how a 60.000s worst
// case produced a problem+json flushed to an already-expired socket.
const budgetSlack = 5 * time.Second

// callClass is which of the three client budgets governs one upstream call.
// Three constants, so a route's worst case is a sum of different numbers rather
// than a product of one.
type callClass string

const (
	jsonCall     callClass = "json"
	probeCall    callClass = "probe"
	manifestCall callClass = "manifest"

	// The two node classes. They are a different family from
	// the three above -- those are the Image Factory's, these are a Talos
	// node's -- and they are read out of internal/talos's own class table for
	// the reason this whole file exists: a guard that restates the number it
	// guards guards nothing.
	nodeProbeCall    callClass = "node-probe"
	nodeFastReadCall callClass = "node-fast-read"
	nodeMutationCall callClass = "node-mutation"

	// A node's bounded streams, added with the hardware view: List and Read,
	// the machine API's file reads. They are the stream class in
	// internal/talos's table and carry no total deadline of their own, so what
	// one of them can ask of a route is its first-byte deadline -- a sysfs
	// attribute is a page at most and arrives in the first message or not at
	// all.
	nodeStreamCall callClass = "node-stream-first-byte"

	// The Kubernetes API's class. A fourth family: the three above are the
	// Image Factory's and the Talos node's, and this is a cluster's own API
	// server, reached with client-go.
	//
	// It is one number rather than a table of verbs: internal/kube sets a
	// single ceiling on its rest configuration. A call that needs a different
	// number is a decision, and a second constant here is where that decision
	// is visible.
	kubeCall callClass = "kube"

	// The second Kubernetes class, added with the service proxy, which is what
	// the paragraph above says happens when a call needs a different number.
	// Behind a proxied call is not the API server answering out of etcd but an
	// arbitrary workload, and a pod that accepts a connection and never answers
	// is the ordinary failure of a broken workload rather than an exceptional
	// one -- so it gets a shorter ceiling of its own, and this row reads it
	// rather than restating it.
	kubeProxyCall callClass = "kube-proxy"

	// The third Kubernetes class, added with exec. Behind it is not the API
	// server and not a workload answering an HTTP request, but a program
	// somebody wrote running to completion -- and this product bounds that
	// tighter than either, because a management screen is not where long work
	// belongs.
	kubeExecCall callClass = "kube-exec"

	// The fourth, added with the apps screen: every node's kubelet summary,
	// read through the API server's node proxy concurrently and under ONE
	// shared deadline. It is one call in a row for that reason -- however many
	// nodes there are, the reads together cannot take longer than this -- and
	// it is its own constant because behind it is a kubelet, and a powered-off
	// node is the ordinary state of a homelab rather than an exception.
	kubeSummaryCall callClass = "kube-summary"

	// The fifth family, added with the newest-patch chain: the Kubernetes release
	// list on dl.k8s.io, one small file per minor between the cluster and the
	// target. It is one call in a row however many minors lie between, for the
	// reason kubeSummaryCall is: they are asked at the same time under ONE shared
	// deadline, so together they cannot take longer than k8srelease.Budget.
	kubernetesReleasesCall callClass = "kubernetes-releases"

	// The sixth family: the operator's own webhook receiver, which only the
	// test message route waits for. One attempt, with the sender's deadline.
	webhookCall callClass = "webhook"
)

// kubernetesReleasesLookup is the call the three routes that build a Kubernetes
// plan make, declared once so they cannot drift apart. It is made only when the
// target is more than one minor away; a row declares the worst case.
var kubernetesReleasesLookup = upstreamCall{
	name: "k8srelease: the newest stable patch of every minor on the way, concurrently under one " +
		"deadline (only when the target is more than one minor away)",
	class: kubernetesReleasesCall,
}

// upstreamCall is one call a route makes in series: what it is, and which
// budget class governs it.
type upstreamCall struct {
	name  string
	class callClass
}

// budget reads the class's constant out of internal/imagefactory rather than
// restating it, so moving one of the three shows up here as a changed verdict
// instead of as nothing at all.
func (u upstreamCall) budget() (time.Duration, bool) {
	switch u.class {
	case jsonCall:
		return imagefactory.DefaultTimeout, true
	case probeCall:
		return imagefactory.ProbeTimeout, true
	case manifestCall:
		return imagefactory.ManifestTimeout, true
	case nodeProbeCall:
		return talos.ClassProbe.Deadline(), true
	case nodeFastReadCall:
		return talos.ClassFastRead.Deadline(), true
	case nodeMutationCall:
		return talos.ClassMutation.Deadline(), true
	case nodeStreamCall:
		return talos.ClassStream.FirstByte(), true
	case kubeCall:
		return kube.CallBudget, true
	case kubeProxyCall:
		return kube.ProxyBudget, true
	case kubeExecCall:
		return kube.ExecBudget, true
	case kubeSummaryCall:
		return kube.SummaryBudget, true
	case kubernetesReleasesCall:
		return k8srelease.Budget, true
	case webhookCall:
		return alerting.AttemptTimeout, true
	default:
		return 0, false
	}
}

// manifestRouteCalls is what a manifest route does at worst: discovery once,
// then one call per object in the manifest.
//
// The multiplier is written out rather than hidden in a sentence, because it is
// the whole character of these two routes. Every other row in this table has a
// call count somebody can count in the handler; here it is the number of
// documents in a file an operator pasted, and the only reason it is a number at
// all is kube.MaxManifestObjects. Remove that cap and this row becomes
// unwriteable -- which is the honest signal that the route would then have no
// worst case.
func manifestRouteCalls() []upstreamCall {
	calls := []upstreamCall{
		{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
		{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
		{name: "Kubernetes: discovery, /api", class: kubeCall},
		{name: "Kubernetes: discovery, /apis", class: kubeCall},
		{name: "Kubernetes: discovery, /api/v1", class: kubeCall},
		{name: "Kubernetes: discovery, /apis/apps/v1", class: kubeCall},
	}
	for i := range kube.MaxManifestObjects {
		calls = append(calls, upstreamCall{
			name:  fmt.Sprintf("Kubernetes: object %d of the manifest (a get, or an apply)", i+1),
			class: kubeCall,
		})
	}
	return calls
}

// manifestClippingRationale is the argument both manifest rows owe.
const manifestClippingRationale = "The sum describes a manifest at the 256-object cap where every single call " +
	"times out, which is a cluster that is not answering at all -- and forty-five " +
	"seconds establishes that. A manifest somebody actually pasted is tens of " +
	"objects against an API server that answers in milliseconds: sixty objects " +
	"planned in 0.02s against the in-process fake, measured. What made that " +
	"number worth measuring was the opposite finding: with client-go's default " +
	"rate limit of 5 requests a second the same sixty took 10.0s inside this " +
	"process, and the route would have blamed the cluster for it."

// accessReviewCalls is one SelfSubjectAccessReview per permission the identity
// preview checks, plus the discovery the first one triggers.
//
// Derived from the product's own list rather than a number typed here, so a
// permission added to EveryPermissionThisProductUses changes this row instead
// of silently making it wrong.
func accessReviewCalls() []upstreamCall {
	calls := []upstreamCall{
		{name: "Kubernetes: discovery for the authorization group", class: kubeCall},
	}
	for _, p := range kube.EveryPermissionThisProductUses("default") {
		calls = append(calls, upstreamCall{
			name:  fmt.Sprintf("Kubernetes: SelfSubjectAccessReview %s %s", p.Verb, p.Resource),
			class: kubeCall,
		})
	}
	return calls
}

// appsCalls is what the apps list does, in the order it does it. The detail
// route makes the same calls and two more.
func appsCalls() []upstreamCall {
	return []upstreamCall{
		{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
		{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
		{name: "Kubernetes: list replicasets (which Deployment owns them)", class: kubeCall},
		{name: "Kubernetes: list jobs (which CronJob owns them)", class: kubeCall},
		{name: "Kubernetes: list deployments", class: kubeCall},
		{name: "Kubernetes: list statefulsets", class: kubeCall},
		{name: "Kubernetes: list daemonsets", class: kubeCall},
		{name: "Kubernetes: list cronjobs", class: kubeCall},
		{name: "Kubernetes: list pods", class: kubeCall},
		{name: "Kubernetes: every node's kubelet summary, concurrently, under one deadline", class: kubeSummaryCall},
		{name: "Kubernetes: pod metrics (only when every kubelet failed)", class: kubeCall},
	}
}

// sweepCalls is one delete per item a sweep may carry.
//
// Derived from the cap rather than typed here, so raising the cap changes this
// row instead of silently making it wrong.
func sweepCalls() []upstreamCall {
	calls := []upstreamCall{
		{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
		{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
	}
	for i := range kube.MaxSweepItems {
		calls = append(calls, upstreamCall{
			name:  fmt.Sprintf("Kubernetes: delete item %d of the approved plan", i+1),
			class: kubeCall,
		})
	}
	return calls
}

// routeBudget is one row: what the route is, which upstream calls it makes in
// series at worst, what ceiling it declares over all of them, and what that is
// declared to compose to.
//
// The calls are declared by hand and not derived. No static analysis available
// here can be trusted to count sequential upstream calls through a handler --
// they are spread across helper functions, some are conditional, and a cache
// can remove one at runtime without removing it from the worst case. A
// hand-declared list that a human must revisit when they touch the handler is
// more honest than a derived one that is quietly wrong, and this comment is the
// instruction to revisit it.
type routeBudget struct {
	route string

	// calls is the route's *maximum* series of upstream calls, each named and
	// each carrying the budget class that governs it.
	calls []upstreamCall

	// routeDeadline is the one ceiling the route puts over all of them. Zero
	// for a route that makes no upstream call, and required otherwise (R0).
	routeDeadline time.Duration

	// verdict is what the row claims the composition comes to (R3).
	verdict budgetVerdict

	// clipping is whether the row claims its ceiling is shorter than the sum of
	// its calls' budgets (R4).
	clipping clippingVerdict

	// clippingRationale is the argument a clipped row owes and an uncut row
	// must not carry. Required on clipped, empty on uncut.
	clippingRationale string

	// deferredTo names the work that owns the fix. Required on a
	// knownOverBudget row and empty on a withinBudget one.
	deferredTo string

	// why records where the declaration comes from, so the next reader can
	// check it against the handler rather than trusting it.
	why string
}

// nodeFactsCalls is the fixed series of resource reads talos.NodeFacts
// performs. It is a function because three rows make the same walk, and three
// hand-copied lists would drift from each other before they drifted from the
// code.
func nodeFactsCalls() []upstreamCall {
	return []upstreamCall{
		{name: "NodeFacts: SystemInformation Get", class: nodeFastReadCall},
		{name: "NodeFacts: NodeAddress Get (filtered)", class: nodeFastReadCall},
		{name: "NodeFacts: NodeAddress Get (unfiltered fallback)", class: nodeFastReadCall},
		{name: "NodeFacts: Processor List", class: nodeFastReadCall},
		{name: "NodeFacts: MemoryModule List", class: nodeFastReadCall},
		{name: "NodeFacts: Disk List", class: nodeFastReadCall},
		{name: "NodeFacts: LinkStatus List", class: nodeFastReadCall},
		{name: "NodeFacts: ExtensionStatus List", class: nodeFastReadCall},
		{name: "NodeFacts: KubeletSpec Get", class: nodeFastReadCall},
		{name: "NodeFacts: Nodename Get", class: nodeFastReadCall},
		{name: "NodeFacts: HostnameStatus Get", class: nodeFastReadCall},
	}
}

// nodeReadClippingRationale is the argument the two node-read rows owe.
const nodeReadClippingRationale = "Every fast read here is a node answering out of state it already holds, which " +
	"takes milliseconds; the ten-second class deadline is a ceiling for a node that " +
	"is barely answering, not an expectation. A dozen of them at their ceiling is a " +
	"node that cannot serve its own resource state, and being cut there is the right " +
	"outcome: what the operator needs then is the record marked unconfirmed, which is " +
	"exactly what a cut produces."

// hardwareRouteCalls is the hardware view's longest chain of calls that wait
// on each other. See its row for how the chain was chosen.
func hardwareRouteCalls() []upstreamCall {
	return []upstreamCall{
		{name: "NewClusterClient: Version", class: nodeProbeCall},
		{name: "HardwareSample: the cached layout's sensor inputs, found stale", class: nodeStreamCall},
		{name: "discoverSensors: List /sys/class/hwmon", class: nodeStreamCall},
		{name: "discoverSensors: List of every chip directory, concurrently", class: nodeStreamCall},
		{name: "discoverSensors: Read of every chip's name (and probed inputs)", class: nodeStreamCall},
		{name: "discoverSensors: Read of labels, limits and drive models", class: nodeStreamCall},
		{name: "thermalZones: List /sys/class/thermal (no hwmon CPU sensor)", class: nodeStreamCall},
		{name: "thermalZones: Read of zone types and temperatures", class: nodeStreamCall},
		{name: "readSensors: the new layout's inputs", class: nodeStreamCall},
		{name: "first request only: HardwareCounters again after the one-second gap", class: nodeFastReadCall},
	}
}

var routeBudgets = slices.Concat([]routeBudget{
	{
		route: "GET /api/v1/schematics/{id}/assets",
		calls: []upstreamCall{
			{name: "resolveInstallerRepo: slowest concurrent candidate manifest GET", class: manifestCall},
		},
		routeDeadline: handlers.AssetsRouteBudget,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "schematicAssets resolves the installer reference, and resolveInstallerRepo asks " +
			"every candidate repository name at the same time rather than one after the other " +
			"-- so the route's worst case is the slowest single candidate, one manifest " +
			"budget, and not the sum of the candidates. Check that against the function: it " +
			"issues one request per candidate up front and only then walks the answers in " +
			"declared order, so the number of candidates does not enter this row's arithmetic. " +
			"The count is one for that reason and not because there is one candidate -- " +
			"installerCandidates still returns two. A concurrent fan-out is exactly the shape " +
			"a derived count would miscount, which is why this list is declared by hand and " +
			"why whoever changes the handler has to come back and revisit this number. The " +
			"four other references are assembled locally and cost nothing. The bounded " +
			"re-question added later is one call on the warm path, not an additional " +
			"call on the cold path, so it does not lengthen this list. Measured against the " +
			"serial walk before the ceiling existed: status=502 duration=1m0.002907792s, the " +
			"60.000s serial sum arriving against a 60s writeTimeout -- history, not the " +
			"current composition. AssetsRouteBudget is the worst case and the sum only says " +
			"whether it clips.",
	},
	{
		route: "POST /api/v1/schematics",
		calls: []upstreamCall{
			{name: "imagefactory.Author: Extensions", class: jsonCall},
			{name: "imagefactory.Author: CreateSchematic", class: jsonCall},
			{name: "imagefactory.Author: ProbeBuildable", class: probeCall},
		},
		routeDeadline: handlers.CreateRouteBudget,
		verdict:       withinBudget,
		clipping:      clipped,
		clippingRationale: "The route can afford one of its two JSON calls consuming its whole " +
			"budget before the probe, not both. On the pathological case where both do, the " +
			"probe is cut by the route and the record ends unprobed -- the existing fail-safe " +
			"outcome, on a path an operator only reaches through an upstream that is barely " +
			"answering. The clipping is exactly one JSON budget wide, which is the headroom " +
			"CreateRouteBudget adds above its R2 floor.",
		why: "imagefactory.Author issues Extensions, CreateSchematic and ProbeBuildable in " +
			"series, and ProbeBuildable makes the Factory build a ~335MB image synchronously " +
			"-- which is why the third call is the probe class and not the JSON one. The " +
			"ranged-GET fallback inside ProbeBuildable is not a fourth call in the worst " +
			"case: it is reached only on a 405 or a 501, which is an answer arriving quickly, " +
			"never a budget expiring. CreateRouteBudget is the ceiling over all three and the " +
			"composition is computed here rather than asserted.",
	},
	{
		route: "POST /api/v1/clusters",
		calls: append([]upstreamCall{
			{name: "ServerFingerprint: pre-trust TLS handshake", class: nodeProbeCall},
			{name: "NewClusterClient under the uploaded talosconfig: Version", class: nodeProbeCall},
			{name: "MachineConfigYAML: COSI Get", class: nodeFastReadCall},
			{name: "NewClusterClient under the minted certificate: Version", class: nodeProbeCall},
			{name: "connectivity proof: Version", class: nodeProbeCall},
		}, append(nodeFactsCalls(),
			upstreamCall{name: "adoptMembers/Members: cluster.Member List", class: nodeFastReadCall})...),
		routeDeadline: handlers.ImportRouteBudget,
		verdict:       withinBudget,
		clipping:      clipped,
		clippingRationale: "Every fast read here is a node answering out of state it already " +
			"holds, which takes milliseconds; the ten-second class deadline is a ceiling for " +
			"a node that is barely answering, not an expectation. Twelve of them at their " +
			"ceiling is a node that cannot serve its own resource state, and an adoption " +
			"that is still reading hardware facts ninety seconds in has not adopted " +
			"anything -- being cut there is the correct outcome and not a lost one. What " +
			"the clipping must not cut is the part that writes, and it cannot: the store " +
			"writes happen before adoptMembers runs, so a cut during the membership walk " +
			"leaves an adopted cluster whose inventory the supervisors fill in on their " +
			"next pass.",
		why: "inventory.Import makes these in series: the fingerprint probe, one connection " +
			"under the uploaded talosconfig (whose constructor proves itself with Version), " +
			"the single machine-configuration read adoption performs, a second connection " +
			"under the certificate minted from the derived bundle, that connection's own " +
			"Version as the connectivity proof, and then adoptMembers -- which is " +
			"NodeFacts, itself a fixed walk over the resource state, followed by the " +
			"membership list. The two NodeAddress reads are declared as two because the " +
			"unfiltered one is a fallback that runs when the filtered one came back empty, " +
			"which is the worst case this list is about. Whoever changes readNodeFacts has " +
			"to come back and revisit this count; nothing derives it.",
	},
	{
		route: "GET /api/v1/machines/{id}/config",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version", class: nodeProbeCall},
			{name: "MachineConfigYAML: COSI Get", class: nodeFastReadCall},
		},
		routeDeadline: handlers.ConfigRouteBudget,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "machineconfig.Service.Get connects and reads the active MachineConfig resource, " +
			"then redacts and re-renders locally. The redaction and the rendering are CPU and " +
			"touch no node, so they are not upstream calls -- which is why this row is two " +
			"entries and not four.",
	},
	{
		route: "POST /api/v1/machines/{id}/config/plan",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version", class: nodeProbeCall},
			{name: "MachineConfigYAML: COSI Get", class: nodeFastReadCall},
		},
		routeDeadline: handlers.ConfigRouteBudget,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "A plan is the same single read as the view. Everything after it -- merging the " +
			"patches, diffing, computing the apply mode, validating, checking idempotence by " +
			"merging a second time -- happens in this process against bytes it already has.",
	},
	{
		route: "POST /api/v1/machines/{id}/config/apply",
		calls: []upstreamCall{
			{name: "NewClusterClient Version", class: nodeProbeCall},
			{name: "MachineConfigYAML COSI Get", class: nodeFastReadCall},
			{name: "ApplyConfiguration", class: nodeMutationCall},
		},
		routeDeadline: handlers.ConfigRouteBudget,
		verdict:       withinBudget,
		clipping:      clipped,
		clippingRationale: "The mutation class is thirty seconds to *initiate*, and this ceiling is " +
			"thirty seconds for the whole route -- so the apply is clipped by whatever the probe " +
			"and the read before it consumed. That is the right direction for this route and not " +
			"a compromise: an apply whose read took twenty-nine seconds is an apply against a " +
			"node that is barely answering, and initiating a configuration change on such a node " +
			"is the thing to avoid rather than the thing to make more time for. The read happens " +
			"first and fails first.",
		why: "Service.Apply connects once, reads the active configuration, compares the digest of " +
			"that reading with the one the plan gave (local, CPU, no node call), patches exactly " +
			"the bytes it read and sends them with the same client. One client serves the reading " +
			"and the sending, so there is one Version probe and not two. The lock per node that " +
			"makes a second apply on the same node wait is not an upstream call: it ends with the " +
			"request's context, inside this route's ceiling.",
	},
	{
		route: "POST /api/v1/clusters/fingerprint",
		calls: []upstreamCall{
			{name: "ServerFingerprint: pre-trust TLS handshake", class: nodeProbeCall},
		},
		routeDeadline: handlers.FingerprintRouteBudget,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "clusterFingerprint opens one TLS connection to read the certificate the " +
			"operator is about to confirm, and reads nothing else. ServerFingerprint " +
			"carries the probe class itself, so the route ceiling is that plus room for " +
			"the handler's own work rather than a number chosen independently.",
	},
	{
		route: "POST /api/v1/machines",
		calls: append([]upstreamCall{
			{name: "NewClusterClient: Version", class: nodeProbeCall},
		}, append(nodeFactsCalls(), upstreamCall{name: "Members: cluster.Member List", class: nodeFastReadCall})...),
		routeDeadline:     handlers.NodeReadRouteBudget,
		verdict:           withinBudget,
		clipping:          clipped,
		clippingRationale: nodeReadClippingRationale,
		why: "inventory.AddManual connects, reads the node's facts and then asks for the " +
			"membership so the machine's role is read rather than guessed. The two " +
			"NodeAddress reads are declared as two because the unfiltered one runs when " +
			"the filtered one came back empty, which is the worst case. Whoever changes " +
			"readNodeFacts has to come back and revisit this count; nothing derives it.",
	},
	{
		route: "POST /api/v1/machines/{id}/refresh",
		calls: append([]upstreamCall{
			{name: "NewClusterClient: Version", class: nodeProbeCall},
		}, append(nodeFactsCalls(),
			upstreamCall{name: "Version", class: nodeFastReadCall},
			upstreamCall{name: "ServiceList", class: nodeFastReadCall},
			upstreamCall{name: "EtcdMemberList (control-plane nodes only)", class: nodeFastReadCall},
		)...),
		routeDeadline:     handlers.NodeReadRouteBudget,
		verdict:           withinBudget,
		clipping:          clipped,
		clippingRationale: nodeReadClippingRationale,
		why: "inventory.Refresh connects, walks the resource state, and then asks the three " +
			"typed RPCs that have no resource behind them. EtcdMemberList is in the list " +
			"because a control-plane node is the worst case; a worker skips it.",
	},
	{
		route:         "GET /api/v1/machines/{id}/hardware",
		calls:         hardwareRouteCalls(),
		routeDeadline: handlers.HardwareRouteBudget,
		verdict:       withinBudget,
		clipping:      clipped,
		clippingRationale: "Every call after the connection is a node reading its own kernel " +
			"counters or a page of sysfs, which it answers in microseconds; the class " +
			"deadlines are ceilings for a node that is barely answering. A node that cannot " +
			"finish that inside ten seconds is a node the panel should report as not " +
			"answering, and being cut is exactly that report. Nothing is written on any path, " +
			"so a cut loses one refresh of a gauge and the next refresh, a few seconds " +
			"later, asks again.",
		why: "inventory.Hardware connects, then talos.HardwareSample reads everything " +
			"concurrently. The counter, memory, load, mount and resource reads each finish in " +
			"one fast read; the branch that can run longest is the sensors, and that branch is " +
			"what is listed, at its worst: the inputs of a cached layout read and found stale, " +
			"then a whole discovery -- the hwmon class, every chip directory, the names, the " +
			"labels and limits, the thermal-zone fallback and its files -- and the new " +
			"layout's inputs read. Each of those rounds is concurrent and is declared as one " +
			"call, although with more than eight files a round is several waves of eight; the " +
			"route ceiling is the bound that holds whatever the chip count. A first request " +
			"then waits one second, which is not an upstream call, and reads the counters " +
			"again. Whoever changes HardwareSample or discoverSensors has to come back and " +
			"revisit this list; nothing derives it.",
	},
	{
		route: "POST /api/v1/provision/scan",
		calls: []upstreamCall{
			{name: "Dialer.Probe: TLS handshake (per address, bounded by ScanTimeout)", class: nodeProbeCall},
			{name: "ServerFingerprint: second handshake, per address that answered", class: nodeProbeCall},
		},
		routeDeadline: handlers.ScanRouteBudget,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "A scan is the one row here whose worst case is not the sum of its calls: the " +
			"addresses are probed ScanConcurrency at a time, each bounded by " +
			"provision.ScanTimeout, which is far shorter than the probe class. The two " +
			"declared calls are what *one* address costs in series -- a handshake to see " +
			"what is there and a second to read the certificate the operator will compare " +
			"against the console. The route ceiling covers a full /22 at that concurrency, " +
			"which is why it is the largest number in this table and why it is declared " +
			"here rather than inferred from the two classes.",
	},
	{
		route: "POST /api/v1/provision/inspect",
		calls: append([]upstreamCall{
			{name: "NewMaintenanceClient: Version", class: nodeProbeCall},
		}, append(nodeFactsCalls(),
			upstreamCall{name: "Version", class: nodeFastReadCall},
			upstreamCall{name: "Disks", class: nodeFastReadCall},
			upstreamCall{name: "ServerFingerprint: pre-trust TLS handshake", class: nodeProbeCall},
		)...),
		routeDeadline:     handlers.InspectRouteBudget,
		verdict:           withinBudget,
		clipping:          clipped,
		clippingRationale: nodeReadClippingRationale,
		why: "provision.Inspect connects to a machine in maintenance mode, walks the same " +
			"resource state an adopted node's read walks, asks for the disk list the picker " +
			"is built from, and reads the certificate fingerprint on its own connection. " +
			"The fingerprint is a separate handshake on purpose: a value the operator " +
			"confirms has to come from the connection they are about to trust.",
	},
	{
		route:         "POST /api/v1/provision/plan",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "The plan reads the cluster's control-plane count out of fsstore and then works " +
			"locally: it validates, warns and renders the install image. No ceiling, because " +
			"there is no upstream call to put one over -- the same shape as the schematic " +
			"list below.",
	},
	{
		route:         "POST /api/v1/provision/apply",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "The apply validates the same plan, checks the confirmation and submits a job, and " +
			"then answers. Every node call provisioning makes happens inside that job, on " +
			"the engine's own context and not on this request's -- which is the whole " +
			"reason a provisioning run survives a closed tab. This row is the " +
			"one place that is written down.",
	},
	{
		route: "POST /api/v1/clusters/{id}/upgrade/plan",
		calls: append([]upstreamCall{
			{name: "NewClusterClient: Version (per node)", class: nodeProbeCall},
		}, append(nodeFactsCalls(),
			upstreamCall{name: "SecurityState (per node -- which installer it needs)", class: nodeFastReadCall},
			upstreamCall{name: "KernelCmdline + MachineConfig (per node -- configuration drift)", class: nodeFastReadCall},
			upstreamCall{name: "gate: EtcdStatus (per control-plane node)", class: nodeFastReadCall},
			upstreamCall{name: "gate: EtcdMemberList (per control-plane node)", class: nodeFastReadCall},
			upstreamCall{name: "gate: EtcdAlarmList (per control-plane node)", class: nodeFastReadCall},
		)...),
		routeDeadline:     handlers.UpgradeReadRouteBudget,
		verdict:           withinBudget,
		clipping:          clipped,
		clippingRationale: nodeReadClippingRationale,
		why: "The most expensive read in this product, and still a read: it connects to every " +
			"node to read the schematic Talos recorded at install time and how that node " +
			"booted -- the second decides whether it needs the SecureBoot installer -- then " +
			"runs the health " +
			"gate's three etcd reads against every control-plane node. The declared calls are " +
			"what *one* node costs in series; the ceiling covers a homelab-sized cluster of " +
			"them, which is the size this product is for. A cluster large enough to exceed it " +
			"is a cluster whose plan should be built a few nodes at a time, and the ceiling " +
			"saying so is better than a request that never ends.",
	},
	{
		route: "POST /api/v1/clusters/{id}/upgrade/kubernetes/plan",
		calls: []upstreamCall{
			kubernetesReleasesLookup,
			{name: "gate: NewClusterClient Version (per control-plane node)", class: nodeProbeCall},
			{name: "gate: EtcdStatus", class: nodeFastReadCall},
			{name: "gate: EtcdMemberList", class: nodeFastReadCall},
			{name: "gate: EtcdAlarmList", class: nodeFastReadCall},
		},
		routeDeadline: handlers.UpgradeReadRouteBudget,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "Shorter than the Talos plan by exactly the reads that do not apply: a Kubernetes " +
			"upgrade writes no installer image, so there is no schematic to read off each node. " +
			"What is left is the health gate and the versions already in the store, and, when the " +
			"target is more than one minor away, the lookup of the newest patch of every minor " +
			"on the way -- concurrently, under one deadline, so it is one call in the row. It " +
			"shares the Talos plan's ceiling because it is the same screen.",
	},
	{
		route: "POST /api/v1/clusters/{id}/upgrade",
		calls: append([]upstreamCall{
			{name: "NewClusterClient: Version (per node)", class: nodeProbeCall},
		}, append(nodeFactsCalls(),
			upstreamCall{name: "SecurityState (per node -- which installer it needs)", class: nodeFastReadCall},
			upstreamCall{name: "KernelCmdline + MachineConfig (per node -- configuration drift)", class: nodeFastReadCall},
			upstreamCall{name: "gate: EtcdStatus (per control-plane node)", class: nodeFastReadCall},
			upstreamCall{name: "gate: EtcdMemberList (per control-plane node)", class: nodeFastReadCall},
			upstreamCall{name: "gate: EtcdAlarmList (per control-plane node)", class: nodeFastReadCall},
		)...),
		routeDeadline:     handlers.UpgradeReadRouteBudget,
		verdict:           withinBudget,
		clipping:          clipped,
		clippingRationale: nodeReadClippingRationale,
		why: "The submission rebuilds the plan before accepting it -- what the job walks has to " +
			"be what the server just checked -- so it pays the plan route's reads and then " +
			"submits a job. Every call the upgrade itself makes happens inside that job, on " +
			"the engine's context and not on this request's: the ImagePull, the streaming " +
			"upgrade and the verification are all after this response has been written.",
	},
	{
		route: "POST /api/v1/clusters/{id}/upgrade/kubernetes",
		calls: []upstreamCall{
			kubernetesReleasesLookup,
			{name: "gate: NewClusterClient Version (per control-plane node)", class: nodeProbeCall},
			{name: "gate: EtcdStatus", class: nodeFastReadCall},
			{name: "gate: EtcdMemberList", class: nodeFastReadCall},
			{name: "gate: EtcdAlarmList", class: nodeFastReadCall},
		},
		routeDeadline: handlers.UpgradeReadRouteBudget,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "As the Talos submission, against the shorter plan: rebuild, check the " +
			"confirmation, submit. The rebuild asks for the newest patch of the minors on the " +
			"way again, once, under one deadline. The rolling apply happens in the job.",
	},
	{
		route: "POST /api/v1/clusters/{id}/upgrade/confirm",
		calls: append([]upstreamCall{
			kubernetesReleasesLookup,
			{name: "NewClusterClient: Version (per node)", class: nodeProbeCall},
		}, append(nodeFactsCalls(),
			upstreamCall{name: "SecurityState (per node -- which installer it needs)", class: nodeFastReadCall},
			upstreamCall{name: "KernelCmdline + MachineConfig (per node -- configuration drift)", class: nodeFastReadCall},
			upstreamCall{name: "gate: EtcdStatus (per control-plane node)", class: nodeFastReadCall},
			upstreamCall{name: "gate: EtcdMemberList (per control-plane node)", class: nodeFastReadCall},
			upstreamCall{name: "gate: EtcdAlarmList (per control-plane node)", class: nodeFastReadCall},
		)...),
		routeDeadline:     handlers.UpgradeReadRouteBudget,
		verdict:           withinBudget,
		clipping:          clipped,
		clippingRationale: nodeReadClippingRationale,
		why: "It builds the same plan the submission will, and that is the point rather than an " +
			"inefficiency: a token issued against one plan and a run built from another would " +
			"be a confirmation of something that did not happen. For a Kubernetes target that " +
			"is more than one minor away the plan also asks for the newest patch of the minors " +
			"on the way, once, under one deadline; the sum is declared for the one kind that " +
			"has both.",
	},
	{
		route: "POST /api/v1/alerting/test",
		calls: []upstreamCall{
			{name: "alerting.Sender.Send: one POST to the stored webhook address", class: webhookCall},
		},
		routeDeadline: handlers.AlertingTestRouteBudget,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "The handler calls SendTest once, and the sender makes exactly one POST with no " +
			"retry while a request is waiting (retrying is the service's own loop). The class " +
			"is the deadline of that one attempt; the route's ceiling is it plus room for the " +
			"handler's own work.",
	},
	{
		route: "GET /api/v1/clusters/{id}/etcd/members",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version", class: nodeProbeCall},
			{name: "EtcdMemberList", class: nodeFastReadCall},
		},
		routeDeadline: handlers.EtcdRouteBudget,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "One connection to the first control-plane node that answers, and one read. It " +
			"tries the next node when one does not answer, which is why the ceiling has room " +
			"for more than one attempt.",
	},
	{
		route: "DELETE /api/v1/clusters/{id}/etcd/members/{member}",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version", class: nodeProbeCall},
			{name: "EtcdMemberList (to decide whether the quorum survives)", class: nodeFastReadCall},
			{name: "NewClusterClient: Version (a different node -- a member cannot remove itself)", class: nodeProbeCall},
			{name: "EtcdRemoveMemberByID", class: nodeMutationCall},
		},
		routeDeadline: handlers.EtcdRouteBudget,
		verdict:       withinBudget,
		clipping:      clipped,
		clippingRationale: "The mutation's thirty-second budget is a ceiling for a node that is " +
			"barely answering, and the two probes and the read in front of it take milliseconds " +
			"on a node that is well. Forty-five seconds covers the realistic series; a run that " +
			"reaches the ceiling is a control plane that cannot answer a membership read, and " +
			"being cut there is right -- what the operator needs then is to know the cluster is " +
			"not well, not a removal that eventually goes through.",
		why: "The membership is read before the removal because the decision -- would this leave " +
			"the cluster without a quorum -- is about the membership as it is now. The second " +
			"connection is to a different node, because a member cannot remove itself.",
	},
	{
		route:         "GET /api/v1/clusters/{id}/etcd/snapshot",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "A stream, and the only row here that declares no ceiling for a route that does " +
			"reach a node. That is deliberate: EtcdSnapshot is in the stream deadline class, " +
			"which carries a first-byte deadline and an idle timeout rather than a total one, " +
			"and a multi-gigabyte etcd on a slow disk takes as long as it takes. A total " +
			"deadline here would fail the backups that most need to succeed. The route is " +
			"marked Streaming, so the write timeout does not apply to it either.",
	},
	{
		route: "POST /api/v1/clusters/{id}/etcd/restore-plan",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (per control-plane node)", class: nodeProbeCall},
			{name: "SystemStat: boot time (per node)", class: nodeFastReadCall},
			{name: "COSI Get: the EPHEMERAL and ETCD volumes (per node)", class: nodeFastReadCall},
			{name: "List: the etcd data directory (per node)", class: nodeFastReadCall},
			{name: "COSI List: the discovered members (per node)", class: nodeFastReadCall},
			{name: "EtcdMemberList (per node)", class: nodeFastReadCall},
		},
		routeDeadline: handlers.UpgradeReadRouteBudget,
		verdict:       withinBudget,
		clipping:      uncut,
		why:           "It looks at every control-plane node and changes nothing.",
	},
	{
		route: "POST /api/v1/clusters/{id}/etcd/restore-confirm",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (per control-plane node)", class: nodeProbeCall},
			{name: "SystemStat: boot time (per node)", class: nodeFastReadCall},
			{name: "COSI Get: the EPHEMERAL and ETCD volumes (per node)", class: nodeFastReadCall},
			{name: "List: the etcd data directory (per node)", class: nodeFastReadCall},
			{name: "COSI List: the discovered members (per node)", class: nodeFastReadCall},
			{name: "EtcdMemberList (per node)", class: nodeFastReadCall},
		},
		routeDeadline: handlers.UpgradeReadRouteBudget,
		verdict:       withinBudget,
		clipping:      uncut,
		why:           "The same look, so that what is confirmed is what is there.",
	},
	{
		route: "POST /api/v1/clusters/{id}/etcd/restore-run",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (per control-plane node)", class: nodeProbeCall},
			{name: "SystemStat: boot time (per node)", class: nodeFastReadCall},
			{name: "COSI Get: the EPHEMERAL and ETCD volumes (per node)", class: nodeFastReadCall},
			{name: "List: the etcd data directory (per node)", class: nodeFastReadCall},
			{name: "COSI List: the discovered members (per node)", class: nodeFastReadCall},
			{name: "EtcdMemberList (per node)", class: nodeFastReadCall},
		},
		routeDeadline: handlers.UpgradeReadRouteBudget,
		verdict:       withinBudget,
		clipping:      uncut,
		why:           "The same look once more, then a job is started. The wipe and the restore happen in the job.",
	},
	{
		route:         "POST /api/v1/machines/{id}/etcd/restore",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "The third row that reaches a node and declares no ceiling, and the first that is a " +
			"route receiving rather than sending. The upload is EtcdRecover, which is in the " +
			"upload deadline class: no total deadline, because a total deadline on it is a bound " +
			"on how large somebody's etcd is allowed to be. The route is not marked Streaming -- " +
			"that flag is about the response, and this response is a small JSON body -- so what " +
			"the handler clears instead is the server's READ deadline, with " +
			"http.ResponseController, for the same reason and on the other side. The bootstrap " +
			"that follows the upload does carry its class deadline; it is one call and it is " +
			"bounded.",
	},
	{
		route:         "POST /api/v1/machines/{id}/lock",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "store-only: a lock is holzkube-manager's own note about what it should not do, and " +
			"writing it reaches no node. That is why it works on a node that is down, which is " +
			"precisely when somebody wants to set one.",
	},
	{
		route: "POST /api/v1/machines/{id}/remove-from-cluster",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (a peer, or the node itself, for the membership)", class: nodeProbeCall},
			{name: "EtcdMemberList (control-plane nodes only -- does the cluster survive this)", class: nodeFastReadCall},
			{name: "liveness: NewClusterClient Version (per voter, concurrently)", class: nodeProbeCall},
			{name: "liveness: EtcdStatus (per voter, concurrently)", class: nodeFastReadCall},
		},
		routeDeadline: handlers.EtcdRouteBudget,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "The route submits a job and answers 202. What it does in the request is the quorum " +
			"rule for a control-plane node: read etcd's membership and ask each voter whether it " +
			"answers, so that a refusal is an immediate 409 and not a job that fails a moment " +
			"later. A worker makes no upstream call here. The etcd leave, the settle wait, the " +
			"reset and the forget all happen in the job, on the engine's context and not on " +
			"this request's -- which is the point of the change: they used to run here, under " +
			"this route's forty-five seconds, and a client that went away or a budget that " +
			"expired left a node out of etcd and not wiped.",
	},
	{
		route: "POST /api/v1/clusters/{id}/client-certificate",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (proving the new certificate, first node that answers)", class: nodeProbeCall},
		},
		routeDeadline: handlers.EtcdRouteBudget,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "One connection, and it is the whole point of the route rather than an " +
			"incidental read: the certificate is minted locally and written only after a node " +
			"has answered through it. Every machine in the cluster is tried in turn, which is " +
			"why the ceiling has room for more than one attempt -- a cluster where the first " +
			"node happens to be switched off must not conclude that its certificate is bad.",
	},
	{
		route: "GET /api/v1/clusters/{id}/kubernetes",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: /version", class: kubeCall},
			{name: "Kubernetes: list nodes", class: kubeCall},
			{name: "Kubernetes: list pods", class: kubeCall},
			{name: "Kubernetes: list deployments", class: kubeCall},
			{name: "Kubernetes: list namespaces", class: kubeCall},
			{name: "Kubernetes: list services", class: kubeCall},
		},
		routeDeadline: handlers.KubernetesRouteBudget,
		verdict:       knownOverBudget,
		clipping:      clipped,
		deferredTo: "the Kubernetes overview's own follow-up: the four Kubernetes reads are " +
			"issued one after another and could be one call each against a paginated list, " +
			"or concurrent. Until they are, the sum is larger than the ceiling and this row " +
			"says so rather than a number being quietly chosen.",
		clippingRationale: "The ceiling is sized for an API server that answers, which is what a " +
			"list call against Kubernetes does in milliseconds. Summing eight per-call budgets " +
			"describes a case that would mean every one of them timed out in turn -- at which " +
			"point the answer an operator needs is 'this cluster is not answering', and " +
			"forty-five seconds is long enough to establish that and short enough that the " +
			"screen says it rather than hanging.",
		why: "The first route in this product that speaks to two upstreams in series, and the " +
			"one row in this table whose worst case is deliberately larger than its ceiling. " +
			"Two Talos calls find the API server's address -- the endpoint is read from the " +
			"node's own configuration rather than assembled, because a cluster behind a " +
			"virtual address is where assembling is wrong -- and then four reads go to the " +
			"cluster. Summing every per-call budget gives a number no answer ever takes: " +
			"these are list calls against an API server that either answers in milliseconds " +
			"or is not answering at all, which is what the ceiling is sized for. The clipping " +
			"is the point rather than an oversight: a screen that waited out the full sum " +
			"would be a screen nobody keeps open, and a cluster that needs longer than " +
			"forty-five seconds to list its pods has a finding of its own.",
	},
	{
		route: "POST /api/v1/clusters/{id}/kubernetes/nodes/{node}/cordon",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: patch the node", class: kubeCall},
			{name: "Kubernetes: list nodes (reading the result back)", class: kubeCall},
		},
		routeDeadline: handlers.KubernetesRouteBudget,
		verdict:       knownOverBudget,
		clipping:      clipped,
		deferredTo: "the same follow-up as the overview row: the two Talos calls that find the " +
			"API server's address are repeated per request and could be a short-lived cache, " +
			"which is a decision about staleness rather than a tidy-up.",
		clippingRationale: "A patch and a list against an API server that answers are " +
			"milliseconds. The sum describes every call timing out in turn, and at that point " +
			"the answer is that the cluster is not reachable -- which forty-five seconds " +
			"establishes.",
		why: "The node is read back after the patch rather than echoed, so a cordon that did " +
			"not take cannot look like one that did. That is the second Kubernetes call and it " +
			"is deliberate.",
	},
	{
		route: "POST /api/v1/clusters/{id}/kubernetes/pods/{namespace}/{pod}/restart",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: get the pod (is it owned by anything)", class: kubeCall},
			{name: "Kubernetes: delete the pod", class: kubeCall},
		},
		routeDeadline: handlers.KubernetesRouteBudget,
		verdict:       knownOverBudget,
		clipping:      clipped,
		deferredTo: "the same follow-up as the overview row: the two Talos calls that find the " +
			"API server's address are made per request and could be cached for a short while, " +
			"which is a decision about staleness rather than a tidy-up.",
		clippingRationale: "A get and a delete against an API server that answers are " +
			"milliseconds. The sum describes every call timing out in turn, at which point the " +
			"answer is that the cluster is unreachable.",
		why: "The get is not incidental: the route refuses to delete a pod no controller owns, " +
			"and it can only know that by asking. A restart that skipped the read would be a " +
			"delete with a friendlier name.",
	},
	{
		route: "POST /api/v1/clusters/{id}/kubernetes/deployments/{namespace}/{deployment}/scale",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: get the scale subresource", class: kubeCall},
			{name: "Kubernetes: put the scale subresource", class: kubeCall},
		},
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above.",
		clippingRationale: "as above: two small calls against a cluster that answers.",
		why: "The subresource is read before it is written because that is what the API expects " +
			"-- a scale carries a resource version -- and it is the same pair kubectl scale makes.",
	},
	{
		route: "POST /api/v1/clusters/{id}/kubernetes/deployments/{namespace}/{deployment}/restart",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: patch the deployment's pod template", class: kubeCall},
		},
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above.",
		clippingRationale: "as above: one small call against a cluster that answers.",
		why: "One patch, and the deployment controller does the rest under its own strategy. " +
			"That is the whole difference from deleting the pods: this keeps the workload up.",
	},
	{
		route:             "POST /api/v1/clusters/{id}/kubernetes/manifest/plan",
		calls:             manifestRouteCalls(),
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above, plus one of this route's own: the per-object existence check is a get each, and the API server can answer a list per resource instead. That is a real improvement and it changes what the plan means for an object created between the list and the apply, which is a decision rather than a tidy-up.",
		clippingRationale: manifestClippingRationale,
		why: "The plan asks the cluster about every object, one at a time, because that is what " +
			"makes \"create\" and \"update\" true rather than guessed. Discovery is fetched once " +
			"per client and cached in memory -- measured: four discovery calls for a sixty-object " +
			"manifest, not two hundred and forty.",
	},
	{
		route:             "POST /api/v1/clusters/{id}/kubernetes/manifest/apply",
		calls:             manifestRouteCalls(),
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above.",
		clippingRationale: manifestClippingRationale,
		why: "One server-side apply per object, and every object is attempted even after one " +
			"fails: an apply that gave up on the sixth of ten would leave five written and say " +
			"nothing about which. So the worst case is the whole manifest, not the prefix before " +
			"the first failure.",
	},
	{
		route: "POST /api/v1/clusters/{id}/kubernetes/services/{namespace}/{service}/proxy",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: get the service (is it there at all)", class: kubeCall},
			{name: "Kubernetes: the proxy subresource (an arbitrary workload answers)", class: kubeProxyCall},
		},
		routeDeadline: handlers.KubernetesRouteBudget,
		verdict:       knownOverBudget,
		clipping:      clipped,
		deferredTo:    "as above for the two Talos calls.",
		clippingRationale: "The last call is the only one in this table whose far end is not " +
			"infrastructure but somebody's workload, which is why it has a ceiling of its own " +
			"at twenty seconds instead of sixty. A pod that accepts the connection and never " +
			"answers is an ordinary broken workload, and the operator needs to be told that " +
			"rather than kept waiting for it.",
		why: "The service is read before it is proxied so that 'there is no such service' is a " +
			"different answer from 'that path is not served'. An operator chasing a health " +
			"endpoint needs to know which of the two it is.",
	},
	{
		route: "GET /api/v1/clusters/{id}/kubernetes/pods/{namespace}/{pod}/containers",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: get the pod", class: kubeCall},
		},
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above for the two Talos calls.",
		clippingRationale: "one get against an API server that answers.",
		why: "The whole answer is one pod object: the container statuses, the last termination " +
			"state and the images are all on it. Nothing else has to be asked.",
	},
	{
		route: "GET /api/v1/clusters/{id}/kubernetes/pods/{namespace}/{pod}/log",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: get the pod (which containers does it have)", class: kubeCall},
			{name: "Kubernetes: the log subresource", class: kubeCall},
		},
		routeDeadline: handlers.KubernetesRouteBudget,
		verdict:       knownOverBudget,
		clipping:      clipped,
		deferredTo:    "as above.",
		clippingRationale: "A log read is bounded by kube.MaxLogBytes and by the tail the product " +
			"asks for, so the far end sends a megabyte at most rather than following the file.",
		why: "The pod is read first because the container has to be resolved before the log can " +
			"be asked for, and because naming the wrong container is refused rather than guessed.",
	},
	{
		route: "GET /api/v1/clusters/{id}/kubernetes/events",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: list events", class: kubeCall},
		},
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above.",
		clippingRationale: "one list, bounded to 500 items by the request itself.",
		why: "The limit is the server's and so is the field selector: a cluster with thousands " +
			"of events must not send all of them so that four can be shown.",
	},
	{
		route: "GET /api/v1/clusters/{id}/kubernetes/pods/{namespace}/{pod}/events",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: list events with a field selector", class: kubeCall},
		},
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above.",
		clippingRationale: "as above, and narrower: the selector is on the object.",
		why: "Filtered by the SERVER on involvedObject, so a detail screen cannot show another " +
			"object's failures under this object's name.",
	},
	{
		route: "POST /api/v1/clusters/{id}/kubernetes/object",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: discovery, /api", class: kubeCall},
			{name: "Kubernetes: discovery, /apis", class: kubeCall},
			{name: "Kubernetes: discovery, /api/v1", class: kubeCall},
			{name: "Kubernetes: discovery, /apis/apps/v1", class: kubeCall},
			{name: "Kubernetes: get the object", class: kubeCall},
		},
		routeDeadline: handlers.KubernetesRouteBudget,
		verdict:       knownOverBudget,
		clipping:      clipped,
		deferredTo:    "as above for the two Talos calls.",
		clippingRationale: "Discovery is fetched once per client and cached in memory, so the " +
			"four discovery calls are a first-request cost rather than a per-request one. The " +
			"get is one small read.",
		why: "The kind is resolved through the cluster's own discovery, the same way a manifest's " +
			"is, so this works for a CustomResourceDefinition this build has never heard of.",
	},
	{
		route: "GET /api/v1/clusters/{id}/kubernetes/identity",
		calls: append([]upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
		}, accessReviewCalls()...),
		routeDeadline: handlers.KubernetesRouteBudget,
		verdict:       knownOverBudget,
		clipping:      clipped,
		deferredTo: "one of this route's own: the twelve checks are twelve " +
			"SelfSubjectAccessReviews because that is the API -- there is no batch form. A " +
			"SubjectAccessReview per namespace would be the same count. Concurrency would " +
			"help and changes nothing about correctness, so it is deferred rather than " +
			"guessed at now.",
		clippingRationale: "An access review is an in-memory RBAC evaluation on the API server " +
			"and answers in single-digit milliseconds. The sum describes every one of them " +
			"timing out in turn, which is a cluster that is not answering.",
		why: "One review per permission this product actually uses, asked as the identity in " +
			"question -- the only honest answer, because RBAC is the cluster's own arrangement " +
			"and anything computed here would be a guess about somebody else's configuration.",
	},
	{
		route: "POST /api/v1/clusters/{id}/kubernetes/identity",
		calls: []upstreamCall{},
		// It writes one field on a local record. The Kubernetes API is not
		// asked at all, which is why the preview above exists as its own route.
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "Storing whose name requests arrive under touches nothing upstream. What it changes " +
			"is what every later request looks like to the cluster, which is why it is " +
			"Destructive and under the cluster lock.",
	},
	{
		route: "GET /api/v1/clusters/{id}/kubernetes/workloads",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: list deployments", class: kubeCall},
			{name: "Kubernetes: list statefulsets", class: kubeCall},
			{name: "Kubernetes: list daemonsets", class: kubeCall},
			{name: "Kubernetes: list jobs", class: kubeCall},
			{name: "Kubernetes: list cronjobs", class: kubeCall},
		},
		routeDeadline: handlers.KubernetesRouteBudget,
		verdict:       knownOverBudget,
		clipping:      clipped,
		deferredTo: "the five lists are issued in series and could be concurrent. That is a " +
			"real improvement and it changes nothing about correctness, so it is deferred " +
			"rather than a number being quietly chosen now.",
		clippingRationale: "Five small list calls against an API server that answers are " +
			"milliseconds. The sum describes every one of them timing out in turn, which is a " +
			"cluster that is not answering.",
		why: "A cluster is not only its Deployments: the storage layer is a DaemonSet, the " +
			"database a StatefulSet, the backup a CronJob. One call per kind is what listing " +
			"them costs, and the alternative -- showing only Deployments -- was the defect.",
	},
	{
		route: "POST /api/v1/clusters/{id}/kubernetes/workloads/{kind}/{namespace}/{name}/scale",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: get the scale subresource", class: kubeCall},
			{name: "Kubernetes: put the scale subresource", class: kubeCall},
		},
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above for the two Talos calls.",
		clippingRationale: "two small calls against a cluster that answers.",
		why: "Through the kind's own scale subresource, the same pair kubectl scale makes. A " +
			"DaemonSet is refused before any call: its size is how many nodes match.",
	},
	{
		route: "POST /api/v1/clusters/{id}/kubernetes/workloads/{kind}/{namespace}/{name}/restart",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: patch the pod template", class: kubeCall},
		},
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above.",
		clippingRationale: "one small patch against a cluster that answers.",
		why: "One patch, and the controller does the replacing under its own strategy. A Job is " +
			"refused before any call: it runs to completion rather than being kept running.",
	},
	{
		route: "GET /api/v1/clusters/{id}/kubernetes/resources",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: list configmaps", class: kubeCall},
			{name: "Kubernetes: list secrets (names and keys only)", class: kubeCall},
			{name: "Kubernetes: list persistentvolumeclaims", class: kubeCall},
			{name: "Kubernetes: list ingresses", class: kubeCall},
			{name: "Kubernetes: list horizontalpodautoscalers", class: kubeCall},
			{name: "Kubernetes: list poddisruptionbudgets", class: kubeCall},
		},
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "the same follow-up as the workloads row: six lists in series that could be concurrent.",
		clippingRationale: "Six small list calls against an API server that answers are milliseconds.",
		why: "Each of the six answers a question the workload list cannot -- where the setting " +
			"lives, why a URL does not reach the cluster, why a claim is Pending, why a replica " +
			"count goes back, why a drain refuses.",
	},
	{
		route: "POST /api/v1/clusters/{id}/kubernetes/delete",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: discovery, /api", class: kubeCall},
			{name: "Kubernetes: discovery, /apis", class: kubeCall},
			{name: "Kubernetes: discovery, the group's resources", class: kubeCall},
			{name: "Kubernetes: delete the object", class: kubeCall},
		},
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above for the two Talos calls.",
		clippingRationale: "Discovery is cached per client; the delete is one small call.",
		why: "The kind is resolved through the cluster's own discovery, so this reaches a " +
			"CustomResourceDefinition too. There is no label selector and no delete-all: the " +
			"operations that remove many things at once are the ones where a mistake is " +
			"unbounded.",
	},
	{
		route: "GET /api/v1/clusters/{id}/kubernetes/nodes/{node}",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: get the node", class: kubeCall},
			{name: "Kubernetes: list the pods on it, by field selector", class: kubeCall},
		},
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above for the two Talos calls.",
		clippingRationale: "two small reads against a cluster that answers.",
		why: "The pods are needed to add up what the scheduler has already reserved, and the " +
			"selector is the SERVER's: a cluster with ten thousand pods must not send all of " +
			"them so that one node's can be counted.",
	},
	{
		route: "GET /api/v1/clusters/{id}/kubernetes/usage",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: node metrics", class: kubeCall},
			{name: "Kubernetes: pod metrics", class: kubeCall},
		},
		routeDeadline: handlers.KubernetesRouteBudget,
		verdict:       knownOverBudget,
		clipping:      clipped,
		deferredTo:    "as above for the two Talos calls.",
		clippingRationale: "Two reads against metrics-server, which answers from memory. On a " +
			"cluster without one the first answers 404 immediately and the second is never made.",
		why: "Through the aggregation layer, so a cluster with no metrics-server answers 404 on " +
			"the whole group -- which this route reports as 'nobody is collecting this' rather " +
			"than as zeroes or as the cluster being unreachable.",
	},
	{
		route:         "GET /api/v1/clusters/{id}/kubernetes/apps",
		calls:         appsCalls(),
		routeDeadline: handlers.KubernetesRouteBudget,
		verdict:       knownOverBudget,
		clipping:      clipped,
		deferredTo:    "as above for the two Talos calls.",
		clippingRationale: "Seven list calls against a cluster that answers, then the kubelets " +
			"under a shared ten-second ceiling of their own -- which is what keeps a dead node " +
			"from spending the route's budget. The metrics fallback is made only when every " +
			"kubelet failed, and answers 404 at once on a cluster without metrics-server.",
		why: "The controllers are listed BEFORE the pods, so that every pod's ReplicaSet or Job is " +
			"already known when the pod is read. The usage is read from each node's kubelet " +
			"through the API server's proxy, because Talos ships no metrics-server and every " +
			"kubelet measures anyway; only the nodes the listed pods run on are asked.",
	},
	{
		route: "GET /api/v1/clusters/{id}/kubernetes/apps/{namespace}/{kind}/{name}",
		calls: append(appsCalls(),
			upstreamCall{name: "Kubernetes: list services (which select its pods)", class: kubeCall},
			upstreamCall{name: "Kubernetes: list events (about it, its ReplicaSets or Jobs, its pods)", class: kubeCall},
		),
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above for the two Talos calls.",
		clippingRationale: "the list route's reads, narrowed to one namespace, and two more lists.",
		why: "The app is computed exactly as the list computes it, so the page and the row that " +
			"was clicked cannot disagree -- which costs the same seven lists rather than a get. " +
			"Only the nodes this app's pods run on are asked for usage. The events are one " +
			"namespace list filtered here, not one field-selected question per pod.",
	},
	{
		route: "POST /api/v1/clusters/{id}/kubernetes/pods/{namespace}/{pod}/exec",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: get the pod (which container)", class: kubeCall},
			{name: "Kubernetes: the exec subresource (somebody's program runs)", class: kubeExecCall},
		},
		routeDeadline: handlers.KubernetesRouteBudget,
		verdict:       knownOverBudget,
		clipping:      clipped,
		deferredTo:    "as above for the two Talos calls.",
		clippingRationale: "The last call runs a program somebody else wrote, so it gets a " +
			"ceiling of its own at thirty seconds rather than sixty. Anything slower than that " +
			"is a thing to run as a Job rather than from a management screen, and the route " +
			"says so by stopping.",
		why: "The pod is read first because the container has to be resolved before a command " +
			"can be sent, and because naming the wrong one is refused rather than guessed.",
	},
	{
		route: "GET /api/v1/clusters/{id}/wall",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: list nodes", class: kubeCall},
			{name: "Kubernetes: list workloads (five kinds, in series)", class: kubeCall},
			{name: "Kubernetes: list nodes and pods again, for capacity", class: kubeCall},
			{name: "Kubernetes: list events", class: kubeCall},
		},
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above for the two Talos calls.",
		clippingRationale: "the widest read in this product, and one call rather than five.",
		why: "ONE route for the whole screen, and that is the decision this row exists to record. " +
			"A wall makes the same call every few seconds for weeks; five routes would be five " +
			"chances for one to fail while the other four painted a confident picture, with " +
			"nothing on the screen to say which quarter was stale. It costs more per call than " +
			"any other read here and is made by one screen, on a timer, which is the trade.",
	},
	{
		route: "GET /api/v1/clusters/{id}/kubernetes/inventory",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: list namespaces", class: kubeCall},
			{name: "Kubernetes: list pods (what is in each)", class: kubeCall},
			{name: "Kubernetes: list resource quotas", class: kubeCall},
			{name: "Kubernetes: list limit ranges", class: kubeCall},
			{name: "Kubernetes: list custom resource definitions", class: kubeCall},
		},
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above for the two Talos calls.",
		clippingRationale: "five list calls against a cluster that answers.",
		why: "The quotas and the limit ranges are read together because the FINDING is the two of " +
			"them disagreeing: a compute quota with no LimitRange refuses every pod that sets no " +
			"requests, and the error names the pod. Objects of the cluster's own kinds are " +
			"deliberately NOT counted -- that would be one more list per definition, and a cluster " +
			"can have two hundred.",
	},
	{
		route: "GET /api/v1/clusters/{id}/kubernetes/access",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: list roles", class: kubeCall},
			{name: "Kubernetes: list cluster roles", class: kubeCall},
			{name: "Kubernetes: list service accounts", class: kubeCall},
			{name: "Kubernetes: list role bindings", class: kubeCall},
			{name: "Kubernetes: list cluster role bindings", class: kubeCall},
			{name: "Kubernetes: list pods (what runs as which account)", class: kubeCall},
		},
		routeDeadline: handlers.KubernetesRouteBudget,
		verdict:       knownOverBudget,
		clipping:      clipped,
		deferredTo:    "as above for the two Talos calls.",
		clippingRationale: "six list calls against a cluster that answers. The cluster roles are " +
			"about seventy rows on any cluster and the largest of the six; it is still one list.",
		why: "Every finding here is two objects disagreeing, so both sides have to be read: a " +
			"binding naming a role that does not exist grants nothing and looks exactly like one " +
			"that works, because RBAC has no referential integrity. The pods are listed because " +
			"nothing else knows what runs as which service account.",
	},
	{
		route: "GET /api/v1/clusters/{id}/kubernetes/storage",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: list storage classes", class: kubeCall},
			{name: "Kubernetes: list persistent volumes", class: kubeCall},
			{name: "Kubernetes: list claims", class: kubeCall},
			{name: "Kubernetes: list pods (who mounts which claim)", class: kubeCall},
		},
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above for the two Talos calls.",
		clippingRationale: "four list calls against a cluster that answers.",
		why: "The pods are listed because nothing else knows who mounts a claim, and the classes " +
			"because a Pending claim's reason is a fact about its class rather than about itself. " +
			"One pod list for the whole answer rather than one question per claim: a cluster has " +
			"more claims than pods.",
	},
	{
		route: "GET /api/v1/clusters/{id}/kubernetes/network",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: list services", class: kubeCall},
			{name: "Kubernetes: list endpoint slices (what is actually behind each)", class: kubeCall},
			{name: "Kubernetes: list pods (what a selector matches)", class: kubeCall},
			{name: "Kubernetes: list network policies", class: kubeCall},
			{name: "Kubernetes: list ingress classes", class: kubeCall},
		},
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above for the two Talos calls.",
		clippingRationale: "five list calls against a cluster that answers.",
		why: "The slices are what makes this worth more than a service list: a Service with no " +
			"endpoints refuses every connection and looks completely healthy. One slice list for " +
			"the whole set rather than one per service, which would turn a screen into a hundred " +
			"round trips.",
	},
	{
		route: "GET /api/v1/clusters/{id}/kubernetes/capacity",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: list nodes", class: kubeCall},
			{name: "Kubernetes: list pods (to add up what is reserved)", class: kubeCall},
		},
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above for the two Talos calls.",
		clippingRationale: "two list calls against a cluster that answers.",
		why: "A node does not report what has been reserved on it -- that is the scheduler's own " +
			"arithmetic, and reproducing it from the pods is the only way to have the number at " +
			"all. It is the figure that exists without a metrics-server, which most clusters are.",
	},
	{
		route: "POST /api/v1/clusters/{id}/kubernetes/workloads/{kind}/{namespace}/{name}/stop",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: get the scale (how many is it running)", class: kubeCall},
			{name: "Kubernetes: patch the annotation (remember the count)", class: kubeCall},
			{name: "Kubernetes: get the scale subresource", class: kubeCall},
			{name: "Kubernetes: put the scale subresource to zero", class: kubeCall},
			{name: "Kubernetes: read the state back", class: kubeCall},
		},
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above for the two Talos calls.",
		clippingRationale: "five small calls against a cluster that answers.",
		why: "The count is read and written down BEFORE the scale, so an interrupted stop leaves " +
			"it recoverable rather than lost. The state is read back afterwards, so a stop that " +
			"did not take cannot look like one that did.",
	},
	{
		route: "POST /api/v1/clusters/{id}/kubernetes/workloads/{kind}/{namespace}/{name}/start",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: get the object (what was written down)", class: kubeCall},
			{name: "Kubernetes: get the scale subresource", class: kubeCall},
			{name: "Kubernetes: put the scale subresource", class: kubeCall},
			{name: "Kubernetes: read the state back", class: kubeCall},
		},
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above.",
		clippingRationale: "four small calls against a cluster that answers.",
		why: "The remembered count is read from the object rather than from this installation's " +
			"store: the cluster is the thing that knows, and this installation can be reinstalled.",
	},
	{
		route: "GET /api/v1/clusters/{id}/kubernetes/sweep",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version (finding a control-plane node)", class: nodeProbeCall},
			{name: "COSI Get: the machine configuration, for the API server's address", class: nodeFastReadCall},
			{name: "Kubernetes: list pods", class: kubeCall},
			{name: "Kubernetes: list jobs", class: kubeCall},
			{name: "Kubernetes: list replicasets", class: kubeCall},
		},
		routeDeadline:     handlers.KubernetesRouteBudget,
		verdict:           knownOverBudget,
		clipping:          clipped,
		deferredTo:        "as above.",
		clippingRationale: "three list calls against a cluster that answers.",
		why: "The plan changes nothing. It is a separate route from the sweep for the reason the " +
			"manifest plan is: this deletion is not recoverable.",
	},
	{
		route:         "POST /api/v1/clusters/{id}/kubernetes/sweep",
		calls:         sweepCalls(),
		routeDeadline: handlers.KubernetesRouteBudget,
		verdict:       knownOverBudget,
		clipping:      clipped,
		deferredTo: "the same follow-up as the manifest apply: the deletions are issued " +
			"one after another and could be concurrent.",
		clippingRationale: "A delete against an API server that answers is milliseconds. The sum " +
			"describes a full plan where every call times out, which is a cluster that is not " +
			"answering.",
		why: "One delete per approved item, and the count is bounded by kube.MaxSweepItems for " +
			"the reason a manifest's objects are: without a cap the route's cost is whatever a " +
			"plan happened to contain.",
	},
	{
		route: "GET /api/v1/clusters/{id}/scale",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version", class: nodeProbeCall},
			{name: "EtcdMemberList", class: nodeFastReadCall},
		},
		routeDeadline: handlers.EtcdRouteBudget,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "The same pair as the member list, because the membership is the only thing on " +
			"this route that leaves the process -- everything else is records already held. " +
			"A membership that cannot be read does not fail the request: it is carried into " +
			"the plan as the reason no control-plane node is offered for removal, because a " +
			"cluster whose etcd is unreachable is exactly the cluster somebody is on this " +
			"screen about.",
	},
	{
		route:         "GET /api/v1/upgrade/talos/check",
		calls:         []upstreamCall{{name: "Factory: versions", class: jsonCall}},
		routeDeadline: handlers.EtcdRouteBudget,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "One Image Factory call, like the release list it is built on, and nothing on a node: " +
			"the versions compared are the ones the inventory last observed, which is what lets " +
			"the dashboard ask without dialling the fleet. The answer starts nothing.",
	},
	{
		route:         "POST /api/v1/clusters/{id}/upgrade/snapshot",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "The same EtcdSnapshot stream as the download route, written into the data directory " +
			"instead of to the caller, so the same reasoning: the stream deadline class carries a " +
			"first-byte deadline and an idle timeout and no total one, because how long a snapshot " +
			"takes is how large the etcd is, and a total deadline here would fail the very " +
			"snapshot the upgrade is waiting for. The handler clears the write deadline for the " +
			"same reason, because the answer comes after the last byte.",
	},
	{
		route:         "GET /api/v1/upgrade/releases",
		calls:         []upstreamCall{{name: "Factory: versions", class: jsonCall}},
		routeDeadline: handlers.EtcdRouteBudget,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "One Image Factory call. It shares the etcd ceiling rather than declaring a third " +
			"number, because both are 'one upstream call plus room for the handler'.",
	},
	{
		route: "POST /api/v1/clusters/create",
		calls: []upstreamCall{
			{name: "NewClusterClient: Version", class: nodeProbeCall},
		},
		routeDeadline: handlers.ImportRouteBudget,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "Creating a cluster mints its PKI locally and then proves the credentials reach " +
			"something: the connectivity check is one connection, whose Version " +
			"probe is the proof. It shares the import route's ceiling because it is the second " +
			"half of the same operation -- this row exists because the completeness guard found " +
			"that it never had one.",
	},
	{
		route:         "GET /api/v1/users",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "store-only: accounts live in this installation's own store and nothing about them " +
			"is on a node. The rows below are the same, and they are listed one by one " +
			"rather than as a prefix because the guard matches whole routes -- a prefix rule " +
			"here would silently cover a future /api/v1/users/{id}/something that does reach " +
			"one.",
	},
	{
		route:         "POST /api/v1/users",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why:           "store-only, and one argon2id hash, which is bounded by its own calibration.",
	},
	{
		route:         "POST /api/v1/users/{id}/role",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why:           "store-only.",
	},
	{
		route:         "POST /api/v1/users/{id}/password",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why:           "store-only, and one argon2id hash.",
	},
	{
		route:         "DELETE /api/v1/users/{id}",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why:           "store-only.",
	},
	{
		route:         "DELETE /api/v1/users/{id}/identity",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why:           "store-only.",
	},
	{
		route:         "POST /api/v1/service-accounts",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "store-only. Note what it deliberately does NOT do: minting a token is one read " +
			"from crypto/rand and one SHA-256, not an argon2id hash. A token is 256 bits and " +
			"stretching it improves nothing, while the stretch would be paid on every API call " +
			"a machine makes.",
	},
	{
		route:         "POST /api/v1/service-accounts/{id}/token",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why:           "store-only.",
	},
	{
		route:         "PUT /api/v1/machines/{id}/labels",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "store-only, and deliberately so: a label is the operator's word about a machine " +
			"and nothing about it is on the machine. That is the same property that makes a " +
			"label safe to select on -- no observation ever overwrites one.",
	},
	{
		route:         "GET /api/v1/machine-classes",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "store-only. It answers each class's selector against the stored inventory rather " +
			"than asking any node, which is what makes the membership a question re-answered on " +
			"every read instead of a second thing to keep in step with the labels.",
	},
	{
		route:         "PUT /api/v1/machine-classes/{id}",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why:           "store-only.",
	},
	{
		route:         "DELETE /api/v1/machine-classes/{id}",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why:           "store-only.",
	},
	{
		route:         "POST /api/v1/cluster-templates/plan",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "store-only, and that is the scope of the feature rather than an accident of this " +
			"route: a plan says what a template would mean for the machines this installation " +
			"already knows about. Applying one is provisioning, and there is no route here that " +
			"does it.",
	},
	{
		route:         "GET /api/v1/clusters/{id}/template",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why:           "store-only: the export is written from the stored records.",
	},
	{
		route:         "GET /api/v1/clusters/{id}/talosconfig",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "store-only: the talosconfig is rendered from the stored bundle and reaches no " +
			"node. Found by the completeness guard along with the row above.",
	},
	{
		route: "GET /api/v1/clusters/{id}/kubeconfig",
		// Five nodes' worth, because this route is a loop and the table has to
		// say how long a loop it is willing to describe. Five is the largest
		// control plane anybody runs; a cluster with more is not a case this
		// ceiling was sized for and the ceiling is what stops it.
		calls:         kubeconfigAttempts(5),
		routeDeadline: handlers.KubeconfigRouteBudget,
		verdict:       withinBudget,
		clipping:      clipped,
		clippingRationale: "The route tries control-plane nodes in turn and stops at the first " +
			"that answers, so the calls above are one node's pair repeated. Sixty seconds is " +
			"four of those pairs at their ceilings, which covers what the fallback exists for: " +
			"a cluster whose first node or two are down. It deliberately does not cover five " +
			"nodes all timing out, because at that point the operator has a cluster-wide " +
			"problem that every other screen is already telling them about, and a longer wait " +
			"adds nothing but the wait. A ceiling that cannot be reached is not a ceiling.",
	},
	{
		route:         "GET /api/v1/clusters/{id}/support-bundle",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "A stream, and the second row here that declares no ceiling for a route that does " +
			"reach nodes -- the etcd snapshot is the other. The reason is the same and it is " +
			"stronger here: a bundle over a fleet connects to every node in turn, and the whole " +
			"point of it is being taken while things are broken, which is when every one of " +
			"those connections is slow. A route ceiling would cut exactly the bundle somebody " +
			"needs. What bounds it instead is per node: support.PerNodeTimeout, so one node " +
			"answering slowly cannot eat the budget of the nodes after it, and each read inside " +
			"carries its own deadline class. The route is marked Streaming, so the server's " +
			"write timeout does not apply either.",
	},
	{
		route:         "GET /api/v1/schematics",
		calls:         nil,
		routeDeadline: 0,
		verdict:       withinBudget,
		clipping:      uncut,
		why: "store-only: the list is read from fsstore and no Factory call is made. It is in " +
			"the table so the table demonstrably distinguishes a route that talks upstream " +
			"from one that does not -- and so R0 has a row that must *not* declare a ceiling.",
	},
}, powerRouteBudgets())

// TestEveryRouteThatReachesUpstreamHasABudgetRow closes the same hole
// allowlist_test.go closed.
//
// The table above is hand-declared, and it has to be: no static analysis
// available here can count sequential upstream calls through a handler. What
// *can* be derived is the set of routes, and a row that nobody wrote for a
// route that exists is the failure mode of every hand-maintained list -- the
// table keeps passing while the route it does not know about composes to
// whatever it composes to.
//
// It does not demand a row for every route. A read that touches nothing has
// nothing to budget, and demanding a row for each of them would make the table
// a list of the whole API and stop anybody reading it. What it demands is that
// a route either has a row or is named below as one that needs none.
func TestEveryRouteThatReachesUpstreamHasABudgetRow(t *testing.T) {
	t.Parallel()

	declared := map[string]bool{}
	for _, row := range routeBudgets {
		declared[row.route] = true
	}

	// Routes that reach no node and no upstream service: authentication, the
	// store-backed reads and writes, the stream fan-out. Each is named rather
	// than matched by prefix, so that adding one is a deliberate edit here.
	noUpstream := map[string]bool{}
	for _, r := range []string{
		"GET /api/v1/system/status", "GET /api/v1/system/dry-run",
		"GET /api/v1/system/version",
		"POST /api/v1/setup", "GET /api/v1/setup",
		"POST /api/v1/auth/login", "POST /api/v1/auth/logout", "POST /api/v1/auth/sudo",
		"GET /api/v1/auth/me", "GET /api/v1/auth/sudo",
		"GET /api/v1/auth/oidc/start", "GET /api/v1/auth/oidc/callback",
		"POST /api/v1/account/password",
		"GET /api/v1/audit",
		"GET /api/v1/schematics/{id}", "DELETE /api/v1/schematics/{id}",
		"GET /api/v1/machines", "GET /api/v1/machines/{id}",
		"GET /api/v1/clusters", "GET /api/v1/clusters/{id}",
		"POST /api/v1/clusters/{id}/lock",
		"DELETE /api/v1/clusters/{id}", "DELETE /api/v1/machines/{id}",
		"GET /api/v1/stream",
		"GET /api/v1/jobs", "GET /api/v1/jobs/{id}", "POST /api/v1/jobs/{id}/cancel",
		"GET /api/v1/machines/{id}/reset-preview", "POST /api/v1/machines/{id}/confirm",
		"POST /api/v1/machines/{id}/reboot", "POST /api/v1/machines/{id}/shutdown",
		"POST /api/v1/machines/{id}/reset",
		// Draining a node submits a job and answers 202. Nothing upstream is
		// called while the request is open, which is the whole reason a drain
		// is a job: it waits out each pod's termination grace period and would
		// outlast any response this server is willing to hold open. Its
		// ceiling is kube.DrainBudget and belongs to the job.
		"POST /api/v1/clusters/{id}/kubernetes/nodes/{node}/drain",
		"GET /api/v1/patches", "POST /api/v1/patches", "GET /api/v1/patches/{id}",
		"GET /api/v1/provision/notices", "POST /api/v1/provision/scan",
		"POST /api/v1/provision/inspect", "POST /api/v1/provision/plan",
		"POST /api/v1/provision/confirm", "POST /api/v1/provision/apply",
		"GET /api/v1/provision/bootstrap-recovery",
		"POST /api/v1/provision/bootstrap-recovery/{cluster}",
		"GET /api/v1/factory/versions", "GET /api/v1/factory/extensions",
		// The Prometheus export reads the read model the supervisors already
		// filled and the job records in the store. It reaches no node, which
		// is the point: a scrape that dialled the fleet would put a request
		// every fifteen seconds against machines that may be the reason
		// somebody is looking.
		"GET /metrics",
		// The wall links are three settings writes and a settings read. They
		// reach no node, which is what makes a credential for a screen cheap to
		// hand out and cheap to revoke: turning a wall off from across the
		// building must not depend on the fleet answering.
		"GET /api/v1/wall-links", "POST /api/v1/wall-links",
		"DELETE /api/v1/wall-links/{id}",
		// The metrics history's two reads. They read the sampler's memory and
		// the inventory's records, and reach no node and no API server: the
		// sampler did the asking, on its own timer, under inventory.
		// HardwareBudget per node and history.AppsBudget per cluster -- which
		// is why a chart of a node that is down still draws the hour before it
		// went, and why these are here rather than rows above.
		"GET /api/v1/machines/{id}/hardware/history",
		"GET /api/v1/clusters/{id}/kubernetes/apps/{namespace}/{kind}/{name}/history",
		// The host's history reads the sampler's memory, and the sampler read
		// this process's own namespace.
		"GET /api/v1/host/history",
		// The host page reads this process's own namespace -- a few files
		// under /sys and /etc and four syscalls -- and reaches no node and no
		// upstream service. Nothing it waits on is on the other end of a wire.
		"GET /api/v1/host",
		// The host actions write one file in the data directory -- the order
		// the root helper picks up -- and reach no node and no upstream
		// service. The helper, not this process, does the rest.
		"POST /api/v1/host/confirm",
		"POST /api/v1/host/actions/reboot",
		"POST /api/v1/host/actions/poweroff",
		"POST /api/v1/host/actions/restart-service",
		"POST /api/v1/host/actions/update",
		"POST /api/v1/host/actions/check-update",
		// The state of a cluster's safety snapshot reads one directory in the
		// data directory. It reaches no node: the snapshot was taken earlier,
		// by the POST that has its own row.
		"GET /api/v1/clusters/{id}/upgrade/snapshot",
		// The scheduled snapshots' four routes read or write the data
		// directory and the cluster record, and start a job; none dials a node
		// while the request is held. The job does that, under the engine, with
		// its own 30-minute ceiling (upgrade.SafetySnapshotTimeout).
		"GET /api/v1/clusters/{id}/backups",
		"PUT /api/v1/clusters/{id}/backups/schedule",
		"POST /api/v1/clusters/{id}/backups/run",
		"GET /api/v1/clusters/{id}/backups/{name}",
		// The configuration drift reads. The difference is worked out from the
		// last reading the watch holds in memory and the baseline in the store;
		// no node is asked while the request is open. The watch reads the nodes
		// on its own timer, each under its own budget (configdrift.ReadBudget).
		"GET /api/v1/machines/{id}/config/drift",
		// Confirming a drift makes the last reading the baseline: it writes one
		// record in the data directory and sends nothing to a node, which is
		// also why a cluster adopted read-only may do it.
		"POST /api/v1/machines/{id}/config/drift/confirm",
		// The alerting setting and what became of it: one settings record in
		// the data directory and the service's memory. Saving an address sends
		// nothing while the request is open; the next pass of the service does.
		"GET /api/v1/alerting", "PUT /api/v1/alerting",
		// The automated etcd restore's upload writes into the data directory,
		// and settling it removes a record there. Neither asks a node.
		"POST /api/v1/clusters/{id}/etcd/restore-snapshot",
		"POST /api/v1/clusters/{id}/etcd/restore-settle",
	} {
		noUpstream[r] = true
	}

	var missing []string
	for _, route := range routeTable(httpapi.Deps{}) {
		name := route.Method + " " + route.Pattern
		if declared[name] || noUpstream[name] {
			continue
		}
		missing = append(missing, name)
	}

	if len(missing) > 0 {
		t.Fatalf("these routes have no row in the budget table and are not named as reaching "+
			"nothing:\n  %s\n\nEither add a row -- with its sequential upstream calls and the "+
			"ceiling it declares -- or name it above as a route that reaches no node. A route "+
			"the table does not know about composes to whatever it composes to, which is the "+
			"failure this guard exists to catch.", strings.Join(missing, "\n  "))
	}
}

// decompose is the per-call arithmetic a failure message prints, so a reader can
// check it rather than trust it.
func (row routeBudget) decompose(t *testing.T) (sum, maxCall time.Duration, detail string) {
	t.Helper()

	var parts []string
	for _, call := range row.calls {
		d, ok := call.budget()
		if !ok {
			t.Fatalf("%s declares the call %q with the unknown budget class %q; every call "+
				"must name one of the three constants that actually govern requests",
				row.route, call.name, call.class)
		}
		sum += d
		if d > maxCall {
			maxCall = d
		}
		parts = append(parts, fmt.Sprintf("%s [%s %s]", call.name, call.class, d))
	}
	if len(parts) == 0 {
		return 0, 0, "no upstream calls"
	}
	return sum, maxCall, strings.Join(parts, " + ")
}

// kubeconfigAttempts is n rounds of the pair the kubeconfig route makes per
// control-plane node it tries.
func kubeconfigAttempts(n int) []upstreamCall {
	calls := make([]upstreamCall, 0, n*2)
	for i := range n {
		calls = append(calls,
			upstreamCall{
				name:  fmt.Sprintf("control-plane node %d: Connect (Version)", i+1),
				class: nodeProbeCall,
			},
			upstreamCall{
				name:  fmt.Sprintf("control-plane node %d: Kubeconfig", i+1),
				class: nodeFastReadCall,
			},
		)
	}
	return calls
}

// TestTheKubernetesPlanRoutesDeclareTheReleaseLookup is here because the table
// is declared by hand and an omitted call changes no sum: a row that left the
// lookup out still composes, still passes TestEveryRouteThatReachesUpstreamHasABudgetRow
// (which asks only that the route has a row, not what is in it) and still
// passes the ratchets. Nothing else would notice. The three routes that build a
// Kubernetes plan are named here, and each has to carry the call.
func TestTheKubernetesPlanRoutesDeclareTheReleaseLookup(t *testing.T) {
	t.Parallel()

	for _, route := range []string{
		"POST /api/v1/clusters/{id}/upgrade/kubernetes/plan",
		"POST /api/v1/clusters/{id}/upgrade/kubernetes",
		"POST /api/v1/clusters/{id}/upgrade/confirm",
	} {
		var found bool
		for _, row := range routeBudgets {
			if row.route != route {
				continue
			}
			found = true
			if !slices.ContainsFunc(row.calls, func(c upstreamCall) bool { return c.class == kubernetesReleasesCall }) {
				t.Errorf("%s builds a Kubernetes plan, which asks dl.k8s.io for the newest patch of "+
					"every minor on the way, and its row declares no call of the class %q. The table "+
					"is declared by hand and an omitted call changes no sum, so nothing else "+
					"notices: add kubernetesReleasesLookup to the row's calls",
					route, kubernetesReleasesCall)
			}
		}
		if !found {
			t.Errorf("%s has no row in the budget table", route)
		}
	}
}

// TestRouteBudgetsComposeAgainstWriteTimeout is the assertion itself: for each
// route, recompute the composition from the constants that actually govern it
// and check the computed verdicts against the declared ones.
func TestRouteBudgetsComposeAgainstWriteTimeout(t *testing.T) {
	for _, row := range routeBudgets {
		t.Run(row.route, func(t *testing.T) {
			sum, maxCall, detail := row.decompose(t)

			// Printed on pass as well as on failure. A table whose arithmetic
			// is only visible when it breaks is a table nobody checks.
			t.Logf("%s: %s = %s sum, largest call %s, route deadline %s, slack %s, writeTimeout %s",
				row.route, detail, sum, maxCall, row.routeDeadline, budgetSlack, writeTimeout)

			// R0, declaration.
			switch {
			case len(row.calls) > 0 && row.routeDeadline == 0:
				t.Errorf("%s makes %d upstream call(s) (%s) and declares no routeDeadline. A "+
					"route that talks upstream without a ceiling has a worst case equal to "+
					"the sum of whatever its callees happen to do, which is the shape this "+
					"table exists to end.\nDeclaration: %s",
					row.route, len(row.calls), detail, row.why)
			case len(row.calls) == 0 && row.routeDeadline != 0:
				t.Errorf("%s makes no upstream call and declares a routeDeadline of %s, which "+
					"it cannot apply to anything.\nDeclaration: %s",
					row.route, row.routeDeadline, row.why)
			}

			// R1, the response-budget composition. Vacuous at a zero deadline.
			r1 := row.routeDeadline == 0 || row.routeDeadline+budgetSlack < writeTimeout

			// R2, no constant is a fiction. Vacuous with no calls.
			r2 := len(row.calls) == 0 || row.routeDeadline >= maxCall

			// R3, the verdict ratchet, failing in both directions.
			computed := knownOverBudget
			if r1 && r2 {
				computed = withinBudget
			}
			if computed != row.verdict {
				t.Errorf("%s computes to %q but the row declares %q.\n"+
					"  calls:          %s\n"+
					"  sum:            %s\n"+
					"  largest call:   %s\n"+
					"  routeDeadline:  %s\n"+
					"  R1 (deadline + %s slack < writeTimeout = %s): %t\n"+
					"  R2 (deadline >= largest call): %t\n"+
					"Declaration: %s\n"+
					"If the route changed, fix the row. If a budget changed, this table is "+
					"where that has to be argued -- and a knownOverBudget row that has become "+
					"within budget must be flipped.",
					row.route, computed, row.verdict,
					detail, sum, maxCall, row.routeDeadline,
					budgetSlack, writeTimeout, r1, r2, row.why)
			}

			if row.verdict == knownOverBudget && row.deferredTo == "" {
				t.Errorf("%s is declared over budget but names no deferred work that owns the "+
					"fix; an undated defect with no owner is the silence this table exists to end",
					row.route)
			}
			if row.verdict == withinBudget && row.deferredTo != "" {
				t.Errorf("%s fits the budget but still points at deferred work (%q); a stale "+
					"reference here is how a closed defect stays open on paper",
					row.route, row.deferredTo)
			}

			// R4, the clipping ratchet, failing in both directions. Clipping is
			// not a failure; an undeclared or misdeclared clipping is.
			computedClipping := uncut
			if sum > row.routeDeadline {
				computedClipping = clipped
			}
			if computedClipping != row.clipping {
				t.Errorf("%s computes to %q but the row declares %q: the declared calls sum to "+
					"%s against a routeDeadline of %s.\n"+
					"  calls: %s\n"+
					"Declaration: %s\n"+
					"A route whose callees can together ask for more than the route will give "+
					"them is clipped, and clipping has to be argued rather than discovered.",
					row.route, computedClipping, row.clipping, sum, row.routeDeadline,
					detail, row.why)
			}
			if row.clipping == clipped && row.clippingRationale == "" {
				t.Errorf("%s is declared clipped and carries no rationale. What gets cut, on "+
					"which path, and with what outcome for the operator is the whole content "+
					"of the claim; without it the row records that something is lost and not "+
					"what", row.route)
			}
			if row.clipping == uncut && row.clippingRationale != "" {
				t.Errorf("%s is declared uncut and carries a clipping rationale (%q); a "+
					"rationale for a cut that does not happen is a claim nothing holds to "+
					"account", row.route, row.clippingRationale)
			}
		})
	}
}

// TestRouteBudgetTableReadsTheRealConstants stops the table drifting into a
// self-consistent fiction. It asserts the values it composes are the ones the
// server and the client actually run with, so a change to any of them shows up
// here as a changed verdict rather than as nothing at all.
//
// It pinned two constants before this round and pins four now, because a table
// that sums three different client budgets can be made to agree with itself
// about numbers nothing runs just as easily as one that multiplied a single
// one. Widened, never deleted: raising writeTimeout is exactly the change that
// should turn this red first.
func TestRouteBudgetTableReadsTheRealConstants(t *testing.T) {
	if writeTimeout != 130*time.Second {
		t.Errorf("writeTimeout = %s, and the declarations in this table were computed against "+
			"130s. Recheck every row rather than editing this line", writeTimeout)
	}
	if imagefactory.DefaultTimeout != 30*time.Second {
		t.Errorf("imagefactory.DefaultTimeout = %s, and the declarations in this table were "+
			"computed against 30s. Recheck every row rather than editing this line",
			imagefactory.DefaultTimeout)
	}
	if imagefactory.ProbeTimeout != 90*time.Second {
		t.Errorf("imagefactory.ProbeTimeout = %s, and the declarations in this table were "+
			"computed against 90s. Recheck every row rather than editing this line",
			imagefactory.ProbeTimeout)
	}
	if imagefactory.ManifestTimeout != 30*time.Second {
		t.Errorf("imagefactory.ManifestTimeout = %s, and the declarations in this table were "+
			"computed against 30s. Recheck every row rather than editing this line",
			imagefactory.ManifestTimeout)
	}
	if alerting.AttemptTimeout != 10*time.Second {
		t.Errorf("alerting.AttemptTimeout = %s, and the test message row was computed against "+
			"10s. Recheck the row rather than editing this line", alerting.AttemptTimeout)
	}
	if k8srelease.Budget != 10*time.Second {
		t.Errorf("k8srelease.Budget = %s, and the three Kubernetes plan rows were computed "+
			"against 10s. Recheck every row rather than editing this line", k8srelease.Budget)
	}
}
