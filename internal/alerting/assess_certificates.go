// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"strconv"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/talos"
)

// Both certificate kinds fire from the rung the screens put a banner up for.
// The rungs themselves are the ones in the views: nothing here counts days to
// decide.

// rung is the verdict for a place on the certificate ladder. A word that is no
// rung says nothing.
func rung(urgency string) (Verdict, Severity) {
	switch urgency {
	case inventory.UrgencyNone, inventory.UrgencyBadge:
		return OK, ""
	case inventory.UrgencyBanner:
		return Firing, SeverityWarning
	case inventory.UrgencyCritical:
		return Firing, SeverityCritical
	}
	return Unknown, ""
}

// left says how long a certificate has. No date: a date has a time zone, and
// the reader of the message is not known to be in ours. Whole days round
// towards zero, so the date decides what zero of them means.
func left(days int, notAfter, now time.Time) string {
	switch {
	case days < 0 || !notAfter.After(now):
		return "has expired"
	case days == 0:
		return "has less than a day left"
	case days == 1:
		return "will expire in 1 day"
	}
	return "will expire in " + strconv.Itoa(days) + " days"
}

// clientCertificate adds the condition about the certificate this installation
// talks to a cluster with. It comes from the stored record, so there is always
// an answer.
func (p *pass) clientCertificate(v inventory.ClusterView, rec model.Cluster) {
	scope := Scope{Kind: KindClientCertificate, Subject: string(v.ID)}
	p.out.Looked[scope] = true
	if rec.Disabled {
		return
	}

	c := Condition{
		Key:     string(KindClientCertificate) + "/" + string(v.ID),
		Kind:    KindClientCertificate,
		Scope:   scope,
		Cluster: clusterRef(rec),
		Hold:    noHold(),
	}
	c.Verdict, c.Severity = rung(v.CertificateUrgency)
	what := "The client certificate for " + c.Cluster.Name + " "
	switch c.Verdict {
	case Firing:
		c.Sentence = what + left(v.ClientCertDaysLeft, v.ClientCertNotAfter, p.in.Now) + "."
	case OK:
		c.Sentence = what + "is valid for a long time again."
	}
	p.add(c)
}

// certificateGroup is what one condition is made of: one authority of a
// cluster, or one issued certificate of one node.
type certificateGroup struct {
	authority bool
	name      string
	node      model.MachineID // empty for an authority
}

// clusterCertificates adds the conditions about the certificates the control
// planes of a cluster hold.
func (p *pass) clusterCertificates(v inventory.ClusterView, rec model.Cluster) {
	scope := Scope{Kind: KindClusterCertificate, Subject: string(v.ID)}
	if rec.Disabled {
		p.out.Looked[scope] = true
		return
	}
	h := v.NodeCertificates
	if h == nil {
		return // not read yet
	}
	all := p.allControlPlanesRead(v.ID, h)
	p.out.Looked[scope] = all

	// The one with the fewest days speaks for its group. Every control plane
	// holds the same authority, and three nodes are not three faults.
	worst := map[certificateGroup]model.NodeCertificate{}
	for _, it := range h.Items {
		node, known := p.machines[it.Machine]
		if !known || node.Disabled {
			continue
		}
		g := certificateGroup{name: it.Name, authority: it.Kind == string(talos.CertificateAuthority)}
		if !g.authority {
			g.node = it.Machine
		}
		if have, seen := worst[g]; !seen || it.NotAfter.Before(have.NotAfter) {
			worst[g] = it
		}
	}

	// The map has no order; Assess sorts what comes out of it by key.
	for g, it := range worst {
		c := Condition{
			Kind:    KindClusterCertificate,
			Scope:   scope,
			Cluster: clusterRef(rec),
			Hold:    noHold(),
		}
		c.Key = string(KindClusterCertificate) + "/" + string(v.ID) + "/"
		what := "The " + g.name + " certificate of " + c.Cluster.Name
		if g.authority {
			c.Key += "authority/" + g.name
		} else {
			c.Key += "issued/" + g.name + "/" + p.nodeID(g.node)
			c.Node = p.nodeRef(p.machines[g.node])
			what += " on " + c.Node.Name
		}
		c.Verdict, c.Severity = rung(it.Urgency)
		// An authority is judged over all control planes. While one of them
		// has not been read, "fine" would be a claim about a node nobody
		// asked.
		if g.authority && !all && c.Verdict == OK {
			c.Verdict = Unknown
		}
		switch c.Verdict {
		case Firing:
			c.Sentence = what + " " + left(it.DaysLeft, it.NotAfter, p.in.Now) + "."
			if !g.authority {
				c.Sentence += " Talos renews it long before that, so a rotation on that node is stuck."
			}
		case OK:
			c.Sentence = what + " is valid for a long time again."
		}
		p.add(c)
	}
}

// allControlPlanesRead reports whether the reading covers every control plane.
//
// The certificate reader hands out a reading even when nodes did not answer. It
// keeps what it knew about them, but right after a restart it knew nothing, and
// then a missing certificate is not a certificate that is gone. A node that is
// switched off never answers and does not count.
func (p *pass) allControlPlanesRead(id model.ClusterID, h *model.CertificateHealth) bool {
	if h.ReadNodes >= h.ControlPlane {
		return true
	}
	have := make(map[model.MachineID]bool, len(h.Items))
	for _, it := range h.Items {
		have[it.Machine] = true
	}
	expected := 0
	for _, m := range p.in.Machines {
		rec, known := p.machines[m.ID]
		if !known || rec.Cluster != id || rec.Role != model.RoleControlPlane || rec.Disabled {
			continue
		}
		if !have[m.ID] {
			return false
		}
		expected++
	}
	return expected > 0
}
