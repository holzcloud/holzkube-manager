// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"github.com/holzcloud/holzkube-manager/internal/configdrift"
	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/model"
)

// configDrift adds one condition per node of the last drift pass. It takes the
// state and the start from the reading and nothing else of it: its sentences
// are written for the screen.
func (p *pass) configDrift(v inventory.ClusterView, rec model.Cluster) {
	scope := Scope{Kind: KindConfigDrift, Subject: string(v.ID)}
	if rec.Disabled {
		p.out.Looked[scope] = true
		return
	}
	if v.ConfigDrift == nil {
		return // not read yet, which is not "no drift"
	}
	p.out.Looked[scope] = true

	for _, it := range v.ConfigDrift.Items {
		node, known := p.machines[it.Machine]
		if !known || node.Disabled {
			continue
		}
		c := Condition{
			Key:     string(KindConfigDrift) + "/" + p.nodeID(it.Machine),
			Kind:    KindConfigDrift,
			Scope:   scope,
			Cluster: clusterRef(rec),
			Node:    p.nodeRef(node),
			Hold:    noHold(),
		}
		name := nodeName(c.Node, c.Cluster)
		switch {
		// A difference counts when the banner does, a day after its start. A
		// node that stopped answering keeps its start.
		case it.Drifting() && p.in.Now.Sub(it.Since) >= configdrift.BannerAfter:
			c.Verdict, c.Severity = Firing, SeverityWarning
			c.Since = it.Since
			c.Sentence = name + " has differed from its baseline for more than a day."
		case it.Drifting():
			c.Verdict = OK
			c.Sentence = name + " no longer has a difference that is more than a day old."
		case it.Judged():
			c.Verdict = OK
			c.Sentence = name + " matches its baseline again."
		}
		p.add(c)
	}
}
