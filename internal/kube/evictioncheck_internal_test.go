// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package kube

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// The client's own rate limiter gives up before the context has ended, with an
// error that does not wrap DeadlineExceeded. That is still no answer: it must
// not come back as a pod the cluster holds.
func TestCheckEvictionsCutShortByTheRateLimiterIsNoAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Success"}`))
			return
		}
		pod := func(name string) string {
			return `{"metadata":{"name":"` + name + `","namespace":"default","ownerReferences":[` +
				`{"apiVersion":"apps/v1","kind":"ReplicaSet","name":"rs","uid":"u","controller":true}]},` +
				`"status":{"phase":"Running"}}`
		}
		_, _ = w.Write([]byte(`{"kind":"PodList","apiVersion":"v1","items":[` + pod("a") + `,` + pod("b") + `]}`))
	}))
	defer srv.Close()

	// Two requests may go at once: the list and the first pod. The second pod
	// would have to wait longer than the context has.
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL, QPS: 0.1, Burst: 2})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	check, err := (&Client{cs: cs}).CheckEvictions(ctx, "w-1", DrainOptions{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, refusals = %v; want DeadlineExceeded", err, check.Refusals)
	}
}
