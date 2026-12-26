// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package upgrade

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/jobs"
	"github.com/holzcloud/holzkube-manager/internal/kube"
	"github.com/holzcloud/holzkube-manager/internal/model"
)

// The gate before a worker's reboot.
//
// A control-plane node has a gate before it is touched: etcd must be able to
// spare it. A worker's gate is this one, and it stands before the first call
// to the node (ImagePull, Upgrade): the job drains the node before it restarts
// it (drainjob.go), and a drain that would not finish is better known before
// anything has been installed. A Talos 1.12 node drains itself, and its drain
// gives up after five minutes and goes on, so there this gate is the only
// thing that stands for a budget. It can only look.
//
// What it checks. Every other node in the cluster is Ready, because losing a
// worker when another one is already out is the second failure and not the first
// (a node whose machine is Disabled here is off on purpose and is not counted),
// and, for every pod a drain would move, the cluster is asked in a dry-run
// eviction whether that pod may go. The server decides that, with its own
// budget logic; nothing is calculated here, and the gate never changes a
// workload.
//
// What it does not do, said once so that nobody takes it for more:
//
//   - It is a snapshot. The drain comes afterwards and the cluster can change
//     in between.
//   - It asks one pod at a time against the state as it is now. Two pods of one
//     budget that allows one disruption both pass; the budget that is dangerous
//     is the one that allows none, and that one is found.
//   - The plan's preview (gate_preview) does not show it. It runs only in the
//     job.
//
// # The bounds of the repeat loop
//
// A gate that is closed is asked again every pollInterval, because the second
// worker of a rolling upgrade meets it while the first one's pods are still
// coming back, and refusing at once would fail every upgrade with more than one
// worker at its second node. Three things bound that loop, and all three are
// this file's, because the job engine bounds nothing here: internal/jobs gives
// Do a context that ends only on shutdown or an operator's cancel, and it has
// no time limit per step.
//
//  1. The budget (WorkerGateBudget, five minutes) is the only time limit the
//     gate has. Without it the loop would run as long as the daemon does.
//  2. The budget also bounds one call. Every pass runs under a context that
//     ends when the budget does, so a Kubernetes that takes the connection and
//     never answers ends the gate with a sentence at the budget and not never.
//     When that context ends while the step's own is alive, it is the end of the
//     budget: the sentence says Kubernetes did not answer, and carries no
//     context error.
//  3. The step's context bounds the loop from outside. The wait between passes
//     is a timer selected against ctx.Done() -- not Deps.Wait, which a test
//     makes return at once and which would turn the loop into a busy one -- and
//     when ctx has ended Do returns the context's error unchanged. Only that
//     lets the engine tell an operator's cancel (the job is cancelled) and a
//     shutdown (the job stays for the restart) from a failure; a sentence in
//     its place would make both of them failed.

// WorkerGateBudget is how long a gate that is closed is asked again before the
// step ends. It is Talos' own patience: its drain gives up after five minutes,
// so a budget that has held for that long is one this upgrade would meet.
const WorkerGateBudget = 5 * time.Minute

// workerGateStepPrefix is the name of the step, before the machine's id.
const workerGateStepPrefix = "check Kubernetes can spare "

// WorkerInput is what the gate read, shown whether it passes or refuses.
type WorkerInput struct {
	// Node is the worker's name in Kubernetes.
	Node string

	// Others is how many other nodes the cluster has that were counted.
	Others int

	// PodsChecked is how many pods a drain would move, which were asked about.
	PodsChecked int

	// Refusals are the pods the cluster would not let go.
	Refusals []kube.EvictionRefusal

	// Unowned are the pods nothing owns: no budget protects them. A refusal
	// only with DrainFirst; a Talos 1.12 node stops them at its reboot.
	Unowned []string

	// NotReady are the other nodes whose Ready is not True, as "name
	// (Ready=state)". Ignored are the nodes left out of that on purpose: their
	// machine is Disabled here.
	NotReady, Ignored []string

	// DrainFirst is set when this product drains the node before the restart
	// (Talos 1.13 and later, not yet on the target): a pod nothing owns would
	// stop that drain, so it refuses here, before the install.
	DrainFirst bool

	// SelfReady is the Ready of the worker being upgraded. It does not close the
	// gate: its reboot takes nothing away from a node that is not serving.
	SelfReady string
}

// WorkerVerdict is the gate's answer.
type WorkerVerdict struct {
	OK bool

	// Skipped is why the gate did not run, when it did not: a cluster this
	// product has no Kubernetes access to, or a node Kubernetes does not know.
	// It is a visible skip and not a pass.
	Skipped string

	// Reason is the sentence for a gate that is closed.
	Reason string

	Input WorkerInput

	// unanswered is a closed gate because Kubernetes could not be asked, as
	// against one that was asked and said no. It decides which sentence the
	// step ends with when the two alternate.
	unanswered bool
}

// workerGateBudget is the budget this run uses.
func (d Deps) workerGateBudget() time.Duration {
	if d.WorkerGateBudget > 0 {
		return d.WorkerGateBudget
	}
	return WorkerGateBudget
}

// decideWorker is the rule, as a pure function of what was read: a gate is open
// when every other node is Ready and no pod would be held. It is separate from
// the reading for the reason decide is: every branch is about a cluster in a
// state that is dear to produce.
//
// Readiness comes before the budget in the sentence, and when both are closed
// both are in it: the operator who fixes one and starts again should not meet
// the other for the first time then.
func decideWorker(in WorkerInput) WorkerVerdict {
	v := WorkerVerdict{Input: in}

	var reasons []string
	if len(in.NotReady) > 0 {
		verb, short := "is", "one node"
		if n := len(in.NotReady); n > 1 {
			verb, short = "are", strconv.Itoa(n)+" nodes"
		}
		reasons = append(reasons, fmt.Sprintf("%s %s not Ready, so this cluster is already %s short of "+
			"what it has. Taking %s down now is the second failure, not the first. Wait until %s Ready again "+
			"(or disable the node if it is meant to stay off)",
			strings.Join(in.NotReady, ", "), verb, short, in.Node, pronounFor(len(in.NotReady))))
	}
	if len(in.Refusals) > 0 {
		held := make([]string, 0, len(in.Refusals))
		for _, r := range in.Refusals {
			held = append(held, r.Pod+": "+r.Reason)
		}
		reasons = append(reasons, fmt.Sprintf("%s would be held on %s: %s. The drain before the restart "+
			"would stop there (and a Talos 1.12 node, which drains itself, does not wait for a budget). Raise "+
			"the replica count of the workload, loosen the budget or move the load, then start the upgrade again",
			podCount(len(in.Refusals)), in.Node, strings.Join(held, "; ")))
	}

	if in.DrainFirst && len(in.Unowned) > 0 {
		reasons = append(reasons, fmt.Sprintf("no controller owns %s on %s, and the drain before the restart "+
			"does not move such a pod, because nothing would recreate it. Delete it or have something own it, "+
			"then start the upgrade again", strings.Join(in.Unowned, ", "), in.Node))
	}

	if len(reasons) == 0 {
		v.OK = true
		return v
	}
	v.Reason = strings.Join(reasons, ". ")
	return v
}

// pronounFor is "it is" for one node and "they are" for several, as the
// sentence about waiting needs it.
func pronounFor(n int) string {
	if n == 1 {
		return "it is"
	}
	return "they are"
}

// podCount is "1 pod" or "3 pods".
func podCount(n int) string {
	if n == 1 {
		return "1 pod"
	}
	return strconv.Itoa(n) + " pods"
}

// summary is the detail of a gate that passed: what it looked at, what it left
// out on purpose, and what it saw and does not refuse for.
func (v WorkerVerdict) summary(name string) string {
	in := v.Input
	others := "no other node to check"
	switch in.Others {
	case 0:
	case 1:
		others = "1 other node Ready"
	default:
		others = strconv.Itoa(in.Others) + " other nodes Ready"
	}
	parts := []string{fmt.Sprintf("Kubernetes can spare %s: %s, %s asked about and none would be held "+
		"(a dry run, nothing was changed)", name, others, podCount(in.PodsChecked))}

	if len(in.Ignored) > 0 {
		parts = append(parts, strings.Join(in.Ignored, ", ")+" left out of the readiness check: its machine "+
			"is switched off on purpose (Disabled here)")
	}
	if in.SelfReady != "" && in.SelfReady != "True" {
		parts = append(parts, fmt.Sprintf("%s is not Ready itself (Ready=%s), so its reboot takes nothing "+
			"away and the gate does not hold it for that", name, in.SelfReady))
	}
	if len(in.Unowned) > 0 {
		parts = append(parts, "pods that no controller owns: "+strings.Join(in.Unowned, ", ")+
			". Talos stops them when the node reboots, nothing recreates them, and no budget protects them. "+
			"This does not hold the gate")
	}
	return strings.Join(parts, "; ")
}

// workerGateStep is the step before a node's upgrade step. One for every node,
// so the wait shows its name while it waits and so that a restart repeats the
// gate and verifies the upgrade, instead of doing both inside one step whose
// interruption nobody could reason about.
func workerGateStep(d Deps, cluster model.ClusterID, id model.MachineID) jobs.Step {
	return jobs.Step{
		Name: workerGateStepPrefix + string(id),

		Do: func(ctx context.Context, job *model.Job) error {
			machines, err := d.Machines(ctx, cluster)
			if err != nil {
				return err
			}
			me, ok := machineByID(machines, id)
			if !ok {
				return fmt.Errorf("upgrade: %s is no longer in the inventory", id)
			}
			detail := &job.Steps[job.Current].Detail

			// Neither is asked anything: Kubernetes is not looked at for them.
			if me.Locked {
				*detail = SkipReason(me)
				return nil
			}
			if me.Role == model.RoleControlPlane {
				*detail = nameOf(me) + " is a control-plane node: etcd's own gate stands in its upgrade " +
					"step, so this one has nothing to check"
				return nil
			}
			var to *Version
			if v, err := ParseVersion(job.Params["to"]); err == nil {
				to = &v
			}
			return d.holdWorkerGate(ctx, cluster, me, machines, to, detail)
		},

		// The gate only reads, and asking it again costs a call and risks
		// nothing: after an interruption it is asked again, which is the safe
		// answer, and the same reasoning as power's gate.
		Happened: func(context.Context, *model.Job) (bool, error) { return false, nil },
	}
}

// drainsFirst reports whether this product will drain the node before it
// restarts it into to: Talos 1.13 or later, not there yet.
func (d Deps) drainsFirst(ctx context.Context, id model.MachineID, to Version) (bool, error) {
	at, err := talosVersionOf(ctx, d, id)
	if err != nil {
		return false, err
	}
	return !sameRelease(at, to) && (at.Major > 1 || at.Minor >= 13), nil
}

// holdWorkerGate asks until the gate is open, the budget ends, or ctx does.
func (d Deps) holdWorkerGate(
	ctx context.Context,
	cluster model.ClusterID,
	me model.Machine,
	machines []model.Machine,
	to *Version,
	detail *string,
) error {
	budget := d.workerGateBudget()
	deadline := d.now().Add(budget)
	var last string

	for {
		remaining := deadline.Sub(d.now())
		if remaining <= 0 {
			return closedGate(me, budget, last)
		}

		// One pass, under a context that ends with the budget: the call that
		// hangs is bounded by it, not only the loop around it.
		passCtx, cancel := context.WithTimeout(ctx, remaining)
		verdict, err := d.evaluateWorker(passCtx, cluster, me, machines, to)
		cancel()

		if ctx.Err() != nil {
			// Cancelled or shutting down. The engine reads exactly this, and a
			// sentence here would make it a failure.
			return ctx.Err()
		}
		switch {
		case err != nil:
			return err
		case verdict.Skipped != "":
			*detail = verdict.Skipped
			return nil
		case verdict.OK:
			*detail = verdict.summary(nameOf(me))
			return nil
		}
		// A pass that could not ask has not learned anything. Near the end of the
		// budget the passes that cannot ask are mostly the budget's own end, in
		// the client's words, and one of them must not replace what an earlier
		// pass found: a pod held by a named budget is the reason the operator can
		// act on, and the gate stays closed either way.
		if !verdict.unanswered || last == "" {
			last = verdict.Reason
		}

		if wait := min(pollInterval, deadline.Sub(d.now())); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			}
		}
	}
}

// closedGate is the failure of a gate that stayed closed for its whole budget.
func closedGate(me model.Machine, budget time.Duration, reason string) error {
	return fmt.Errorf("upgrade: Kubernetes cannot spare %s, and stayed that way for %s: %s. "+
		"Nothing was changed on the node: its image was not pulled and it was not restarted",
		nameOf(me), budget, reason)
}

// evaluateWorker reads the cluster once and decides. An error is only for a
// build that cannot ask at all; everything Kubernetes does wrong is a verdict
// that is not OK, and the loop asks again.
func (d Deps) evaluateWorker(
	ctx context.Context,
	cluster model.ClusterID,
	me model.Machine,
	machines []model.Machine,
	to *Version,
) (WorkerVerdict, error) {
	if d.Kube == nil {
		return WorkerVerdict{}, fmt.Errorf("upgrade: this build was wired without a Kubernetes client, so "+
			"the gate before %s cannot run. A gate that never runs would be a lie, so the upgrade stops", nameOf(me))
	}
	client, err := d.Kube(ctx, cluster)
	if errors.Is(err, kube.ErrNoKubernetesAuthority) {
		return WorkerVerdict{Skipped: "this product has no Kubernetes access to " + string(cluster) +
			" (its stored configuration holds no Kubernetes authority), so the gate did not run for " +
			nameOf(me)}, nil
	}
	if err != nil {
		return unanswered(ctx, err), nil
	}

	nodes, err := client.Nodes(ctx)
	if err != nil {
		return unanswered(ctx, err), nil
	}
	node, ok := kube.FindNodeIn(nodes, me.Hostname, me.Addr)
	if !ok {
		return WorkerVerdict{Skipped: "Kubernetes has no node for " + nameOf(me) +
			" (it never joined, or the cluster has forgotten it), so there is nothing to check"}, nil
	}

	// The nodes this cluster's own inventory says are off on purpose are not
	// counted: the power model keeps them off, and a gate that counted them
	// would refuse every upgrade for as long as an operator had switched one
	// off. They are named in the detail. This is a judgement of this gate and
	// not something Kubernetes says.
	ignored := map[string]bool{}
	for _, m := range machines {
		if !m.Disabled || m.ID == me.ID {
			continue
		}
		if n, found := kube.FindNodeIn(nodes, m.Hostname, m.Addr); found {
			ignored[n.Name] = true
		}
	}

	in := WorkerInput{Node: node.Name, SelfReady: node.Ready}
	for _, n := range nodes {
		switch {
		case n.Name == node.Name:
		case ignored[n.Name]:
			in.Ignored = append(in.Ignored, n.Name)
		default:
			in.Others++
			if n.Ready != "True" {
				in.NotReady = append(in.NotReady, n.Name+" (Ready="+n.Ready+")")
			}
		}
	}

	check, err := client.CheckEvictions(ctx, node.Name, kube.DrainOptions{DeleteLocalData: true})
	if err != nil {
		return unanswered(ctx, err), nil
	}
	in.PodsChecked = check.Checked
	in.Refusals = check.Refusals
	in.Unowned = check.Unowned
	// Asked only when it decides something: before the install (to is set)
	// with a pod nothing owns.
	if to != nil && len(in.Unowned) > 0 {
		in.DrainFirst, err = d.drainsFirst(ctx, me.ID, *to)
		if err != nil {
			// Not taken for "Talos drains it itself": that would open the gate.
			return WorkerVerdict{unanswered: true, Reason: fmt.Sprintf("which Talos %s runs could not "+
				"be read (%v), so whether the pods nothing owns (%s) stop the drain before its restart "+
				"cannot be told", nameOf(me), err, strings.Join(in.Unowned, ", "))}, nil
		}
	}
	return decideWorker(in), nil
}

// unanswered is the verdict for a Kubernetes that could not be asked: not OK,
// because a cluster whose API does not answer is not one that is fine. When the
// pass's context ran out the error is only that, and the sentence does not
// carry it.
func unanswered(ctx context.Context, err error) WorkerVerdict {
	reason := "Kubernetes did not answer before the budget for this gate ended"
	if ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		reason = "Kubernetes did not answer (" + err.Error() + ")"
	}
	return WorkerVerdict{unanswered: true, Reason: reason + ". A cluster whose API does not answer is " +
		"not taken as being fine to go on with"}
}
