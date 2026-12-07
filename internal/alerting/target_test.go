// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
	"github.com/holzcloud/holzkube-manager/internal/secretval"
)

// tokenMark stands for the token an address carries. Wherever it turns up
// outside the request itself, the address got out.
const tokenMark = "SECRETTOKEN-3f9c0a6e51b24f08"

// targetReasons is the whole of what a refused address is told. The reasons are
// written out here, so that one that starts to quote the input is not on it.
var targetReasons = []string{
	"an address is required",
	"the address is longer than 2048 characters",
	"the address must not contain spaces or control characters",
	"the address is not a well-formed URL",
	"the address must start with http:// or https://",
	"the address must name a host",
	"the port must be a number from 1 to 65535",
}

func TestParseTarget(t *testing.T) {
	for _, c := range []struct {
		address         string
		display         string
		plain, loopback bool
	}{
		{"https://ntfy.example.com/holzkube", "https://ntfy.example.com", false, false},
		{"http://192.168.1.10:8080/hook", "http://192.168.1.10:8080", true, false},
		{"https://ntfy.example.com/holzkube?tpl=yes&t={{.title}}&m={{.message}}", "https://ntfy.example.com", false, false},
		{"https://user:pass@example.com/hook", "https://example.com", false, false},
		{"HTTPS://EXAMPLE.COM/x", "https://EXAMPLE.COM", false, false},
		{"http://localhost/x", "http://localhost", true, true},
		{"http://LocalHost:8080/x", "http://LocalHost:8080", true, true},
		{"http://127.0.0.1:9000/x", "http://127.0.0.1:9000", true, true},
		{"http://[::1]:8080/x", "http://[::1]:8080", true, true},
		{"https://[::1]/x", "https://[::1]", false, true},
		{"http://192.168.1.10/x", "http://192.168.1.10", true, false},
		{"http://homeserver:1/x", "http://homeserver:1", true, false},
		{"https://example.com:65535", "https://example.com:65535", false, false},
		{"https://example.com:/x", "https://example.com", false, false},
		{"https://example.com/" + strings.Repeat("a", 2048-len("https://example.com/")), "https://example.com", false, false},
	} {
		got, err := alerting.ParseTarget(secretval.New(c.address))
		if err != nil {
			t.Errorf("%s: refused: %v", c.address, err)
			continue
		}
		if got.Display() != c.display || got.Plain != c.plain || got.Loopback != c.loopback {
			t.Errorf("%s: got %s plain=%t loopback=%t, want %s plain=%t loopback=%t",
				c.address, got.Display(), got.Plain, got.Loopback, c.display, c.plain, c.loopback)
		}
		if want := strings.ToLower(c.display[:strings.Index(c.display, ":")]); got.Scheme != want {
			t.Errorf("%s: scheme %q, want %q", c.address, got.Scheme, want)
		}
	}

	for _, address := range append(rejectedAddresses(), "") {
		got, err := alerting.ParseTarget(secretval.New(address))
		var refused *alerting.URLError
		if !errors.As(err, &refused) {
			t.Errorf("%q: got %+v and %v, want a *URLError", address, got, err)
			continue
		}
		if !slices.Contains(targetReasons, refused.Reason) {
			t.Errorf("%q: the reason %q is not one of the fixed ones", address, refused.Reason)
		}
		if want := "alerting: " + refused.Reason; refused.Error() != want {
			t.Errorf("%q: error %q, want %q", address, refused.Error(), want)
		}
		if got != (alerting.Target{}) {
			t.Errorf("%q: a refused address still gave %+v", address, got)
		}
	}
}

// rejectedAddresses are refused for their shape, and each carries the token
// where one would be: in the path or the query.
func rejectedAddresses() []string {
	return []string{
		"ftp://example.com/" + tokenMark,
		"example.com/hook?token=" + tokenMark,
		"https:///" + tokenMark,
		"https://exa mple.com/" + tokenMark,
		"https://example.com/" + tokenMark + strings.Repeat("a", 2048),
		"https://example.com/" + tokenMark + "\x00",
		"https://example.com/" + tokenMark + "\n",
		"https://example.com/%zz?token=" + tokenMark,
		"mailto:a@b?token=" + tokenMark,
		"javascript:alert('" + tokenMark + "')",
		"http:example.com/" + tokenMark,
		"https://example.com:99999/" + tokenMark,
		"https://example.com:0/" + tokenMark,
		"https://example.com:abc/" + tokenMark,
		"://" + tokenMark,
	}
}

func TestARejectedURLIsNotEchoed(t *testing.T) {
	for _, address := range rejectedAddresses() {
		_, err := alerting.ParseTarget(secretval.New(address))
		if err == nil {
			t.Errorf("%q: not refused", address)
			continue
		}
		said := err.Error() + " " + fmt.Sprintf("%v %+v %#v", err, err, err)
		if strings.Contains(said, tokenMark) {
			t.Errorf("the refusal echoes the address: %s", said)
		}
	}
}

func TestTheTargetShowsOnlySchemeHostAndPort(t *testing.T) {
	got, err := alerting.ParseTarget(secretval.New(
		"https://user:pass@ntfy.example.com:8443/holzkube?token=" + tokenMark + "#" + tokenMark))
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	if want := "https://ntfy.example.com:8443"; got.Display() != want {
		t.Errorf("Display() = %q, want %q", got.Display(), want)
	}
	if said := fmt.Sprintf("%v %+v %#v", got, got, got); strings.Contains(said, tokenMark) || strings.Contains(said, "pass") {
		t.Errorf("the target carries more than scheme, host and port: %s", said)
	}
}
