// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package handlers

import (
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/support"
)

// The support bundle's route.
//
// It exists next to the subcommand rather than instead of it because the two
// are reached from different places: the subcommand is what somebody runs on
// the host when the interface is part of what is broken, and this is what they
// use when it is not -- during an incident an operator is in a browser looking
// at a red dashboard, and telling them to find an SSH session first is telling
// them to do the collection by hand after all.
//
// It streams, and it is marked Streaming for the same reason the etcd snapshot
// is: a bundle over a fleet is tens of megabytes, and buffering one in memory
// to satisfy a write timeout would be buffering it in the middle of the
// incident it documents.

// SupportRoutes serves the bundle.
func SupportRoutes(d httpapi.Deps) []httpapi.Route {
	return []httpapi.Route{
		{
			Method:          http.MethodGet,
			Pattern:         "/api/v1/clusters/{id}/support-bundle",
			RequiresSession: true,
			MinRole:         model.RoleAdmin,
			AuditRead:       true,
			SudoToRead:      true,
			Streaming:       true,
			Action:          "support.bundle",
			Handler:         handler(supportBundle(d)),
		},
	}
}

func supportBundle(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.Support == nil {
			httpapi.WriteProblem(w, r, httpapi.Upstream("upstream.support-unavailable",
				"This instance was started without the support-bundle collector."))
			return
		}

		cluster := model.ClusterID(r.PathValue("id"))
		name := fmt.Sprintf("holzkube-manager-support-%s-%s.tar.gz",
			cluster, time.Now().UTC().Format("20060102T150405Z"))

		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))

		// The collector never fails on a node; it records gaps and carries on,
		// so what can reach fail below is the inventory read, before a byte has
		// been written. Anything later breaks the download off.
		var man support.Manifest
		//nolint:contextcheck // both closures run within the request and use its context
		streamDownload(w, r, d, func(out io.Writer) error {
			var err error
			man, err = d.Support.Write(r.Context(), cluster, out)
			return err
		}, func(err error) { httpapi.WriteInternal(w, r, d.Logger, err) })

		// The gaps are logged rather than sent: the response body is the
		// archive, and the manifest inside it already carries them for whoever
		// opens it. This is for the operator watching the server's own log.
		if len(man.Incomplete) > 0 {
			d.Logger.Warn("support bundle is incomplete",
				"cluster", string(cluster), "gaps", len(man.Incomplete))
		}
	}
}
