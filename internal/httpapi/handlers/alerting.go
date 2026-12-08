// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package handlers

import (
	"errors"
	"math"
	"net/http"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/secretval"
	"github.com/holzcloud/holzkube-manager/internal/store"
)

// The alerting routes: what the webhook channel is set to and what became of
// it, the change of that setting, and one test message.
//
// The webhook address carries a token. It goes in through the PUT and comes out
// of none of these: every answer is the service's view, which has no field for
// it, or the result of a test, which is a fixed word and a status. No error
// here is built from what was sent.
//
// All three are an administrator's, the read too: the view names where this
// installation reports to and what is wrong with it right now.

// AlertingTestRouteBudget is how long the test message route may take: the one
// attempt it makes, which has its own deadline, and room for reading the
// setting and keeping how it went.
const AlertingTestRouteBudget = alerting.AttemptTimeout + 5*time.Second

func alertingConfigured(d httpapi.Deps) *httpapi.Problem {
	if d.Alerting == nil {
		return httpapi.Upstream("upstream.alerting-unavailable",
			"This instance was started without alerting.")
	}
	return nil
}

// AlertingRoutes serves the alerting setting and its test message.
func AlertingRoutes(d httpapi.Deps) []httpapi.Route {
	return []httpapi.Route{
		{
			Method:          http.MethodGet,
			Pattern:         "/api/v1/alerting",
			RequiresSession: true,
			MinRole:         model.RoleAdmin,
			Handler:         handler(getAlerting(d)),
		},
		{
			// Destructive for its sudo window, like wall-link.create and
			// cluster.backup-schedule: this is one of the settings that decide
			// what this product does on its own, and an address set wrongly
			// sends the names of clusters and nodes to somebody else.
			Method:          http.MethodPut,
			Pattern:         "/api/v1/alerting",
			RequiresSession: true,
			MinRole:         model.RoleAdmin,
			Destructive:     true,
			Action:          "alerting.configure",
			Handler:         handler(putAlerting(d)),
		},
		{
			// Not Destructive, like etcd.backup-run: it changes nothing and
			// sends only to the address already stored.
			Method:          http.MethodPost,
			Pattern:         "/api/v1/alerting/test",
			RequiresSession: true,
			MinRole:         model.RoleAdmin,
			Action:          "alerting.test",
			Handler:         handler(testAlerting(d)),
		},
	}
}

func getAlerting(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p := alertingConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}
		view, err := d.Alerting.View(r.Context())
		if err != nil {
			writeAlertingError(w, r, d, err)
			return
		}
		writeJSON(w, http.StatusOK, view)
	}
}

// putAlerting changes the setting. A field left out, or null, stays as it is;
// an empty url removes the address.
func putAlerting(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p := alertingConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}
		var body struct {
			URL           *secretval.Secret `json:"url"`
			Enabled       *bool             `json:"enabled"`
			DisabledKinds *[]string         `json:"disabled_kinds"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			httpapi.WriteProblem(w, r, alertingDecodeProblem(err))
			return
		}

		update := alerting.Update{URL: body.URL, Enabled: body.Enabled}
		if body.DisabledKinds != nil {
			kinds := make([]alerting.Kind, 0, len(*body.DisabledKinds))
			for _, k := range *body.DisabledKinds {
				kinds = append(kinds, alerting.Kind(k))
			}
			update.DisabledKinds = &kinds
		}

		view, err := d.Alerting.Configure(r.Context(), update)
		if err != nil {
			writeAlertingError(w, r, d, err)
			return
		}
		writeJSON(w, http.StatusOK, view)
	}
}

// alertingDecodeProblem names the two ways the address field refuses a value
// before the general sentences get a turn.
func alertingDecodeProblem(err error) *httpapi.Problem {
	const detail = "The webhook address was not taken."
	switch {
	case errors.Is(err, secretval.ErrRedacted):
		return httpapi.Validation(
			"That value is the placeholder this server shows in place of a secret, not an address. "+
				"Leave the field out to keep the stored address.",
			httpapi.FieldError{Field: "url", Reason: "is the placeholder, not an address"})
	case errors.Is(err, secretval.ErrNotAString):
		return httpapi.Validation(detail, httpapi.FieldError{Field: "url", Reason: "must be a string"})
	}
	return decodeProblem(err)
}

// testAlerting sends one test message to the stored address.
//
// The body is not read. An address taken from the request would make this a way
// to have this machine post to anything it can reach.
func testAlerting(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p := alertingConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}
		ctx, cancel := budgetedContext(r, AlertingTestRouteBudget)
		defer cancel()

		result, err := d.Alerting.SendTest(ctx)
		if err != nil {
			writeAlertingError(w, r, d, err)
			return
		}
		// 200 also when the receiver refused it: the route made its attempt,
		// and how it went is the answer.
		writeJSON(w, http.StatusOK, result)
	}
}

// writeAlertingError maps what the service refuses onto the problems the API
// has.
func writeAlertingError(w http.ResponseWriter, r *http.Request, d httpapi.Deps, err error) {
	var invalid *alerting.ValidationError
	var tooSoon *alerting.TooSoonError
	switch {
	case errors.As(err, &invalid):
		httpapi.WriteProblem(w, r, httpapi.Validation("The alerting setting is not valid.",
			httpapi.FieldError{Field: invalid.Field, Reason: invalid.Reason}))
	case errors.Is(err, store.ErrConflict):
		httpapi.WriteProblem(w, r, httpapi.Conflict("store.conflict",
			"The settings were being written by something else, so nothing was saved. Send the change again."))
	case errors.Is(err, alerting.ErrNotConfigured):
		httpapi.WriteProblem(w, r, httpapi.Conflict("conflict.alerting-not-configured",
			"No webhook address is stored, so there is nowhere to send a test message."))
	case errors.Is(err, alerting.ErrDryRun):
		httpapi.WriteProblem(w, r, &httpapi.Problem{
			Type:   httpapi.TypeForbidden,
			Title:  "This instance is running with --dry-run",
			Status: http.StatusForbidden,
			Detail: "A dry run sends nothing, a test message included.",
			Code:   httpapi.CodeDryRun,
		})
	case errors.As(err, &tooSoon):
		httpapi.WriteProblem(w, r, httpapi.RateLimited(int(math.Ceil(tooSoon.RetryAfter.Seconds()))))
	default:
		httpapi.WriteInternal(w, r, d.Logger, err)
	}
}
