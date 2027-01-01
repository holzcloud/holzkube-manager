// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/host/updatestatus"
	"github.com/holzcloud/holzkube-manager/internal/imagefactory"
)

const testHome = "/home/op"

func load(t *testing.T, args []string, env map[string]string) Config {
	t.Helper()
	cfg, err := LoadWith(args, envFrom(env), testHome)
	if err != nil {
		t.Fatalf("LoadWith(%v, %v): %v", args, env, err)
	}
	return cfg
}

// Nothing set anywhere: loopback, 8443, XDG data directory, a five minute sudo
// window and a 24 hour session lifetime.
func TestDefaultsWithoutAnyInput(t *testing.T) {
	cfg := load(t, nil, nil)

	if cfg.Listen != "127.0.0.1:8443" {
		t.Errorf("Listen = %q, want the loopback default", cfg.Listen)
	}
	if want := filepath.Join(testHome, ".local", "share", "holzkube-manager"); cfg.DataDir != want {
		t.Errorf("DataDir = %q, want %q", cfg.DataDir, want)
	}
	if cfg.SudoWindow != 5*time.Minute {
		t.Errorf("SudoWindow = %v, want 5m", cfg.SudoWindow)
	}
	if cfg.SessionLifetime != 24*time.Hour {
		t.Errorf("SessionLifetime = %v, want 24h", cfg.SessionLifetime)
	}
	if cfg.LogLevel != slog.LevelInfo {
		t.Errorf("LogLevel = %v, want info", cfg.LogLevel)
	}
	if cfg.InsecureHTTP {
		t.Error("InsecureHTTP is true by default")
	}
	// Dry-run defaults off. A safety mode that is on unless disabled would
	// make the ordinary case the surprising one, and an operator whose
	// mutations silently did nothing would blame the product rather than the
	// flag.
	if cfg.DryRun {
		t.Error("DryRun is true by default")
	}
	if cfg.TLSCert != "" || cfg.TLSKey != "" {
		t.Errorf("TLS material defaults to %q/%q, want empty", cfg.TLSCert, cfg.TLSKey)
	}
	for _, o := range optionTable("") {
		if got := cfg.Origin(o.name); got != OriginDefault {
			t.Errorf("origin of %s = %q, want %q", o.name, got, OriginDefault)
		}
	}
}

// The precedence of flag over environment over default, demonstrated one option
// at a time rather than in bulk, so a regression names the option it broke.
func TestPrecedenceFlagBeatsEnvBeatsDefault(t *testing.T) {
	cases := []struct {
		option  string
		env     string
		envVal  string
		flagArg string
		wantEnv string
		want    string
		get     func(Config) string
	}{
		{
			option: "listen", env: "HOLZKUBE_MANAGER_LISTEN", envVal: "127.0.0.1:9000",
			flagArg: "--listen=127.0.0.1:9100",
			wantEnv: "127.0.0.1:9000", want: "127.0.0.1:9100",
			get: func(c Config) string { return c.Listen },
		},
		{
			option: "sudo-window", env: "HOLZKUBE_MANAGER_SUDO_WINDOW", envVal: "9m",
			flagArg: "--sudo-window=11m",
			wantEnv: "9m0s", want: "11m0s",
			get: func(c Config) string { return c.SudoWindow.String() },
		},
		{
			option: "session-lifetime", env: "HOLZKUBE_MANAGER_SESSION_LIFETIME", envVal: "2h",
			flagArg: "--session-lifetime=3h",
			wantEnv: "2h0m0s", want: "3h0m0s",
			get: func(c Config) string { return c.SessionLifetime.String() },
		},
		{
			option: "log-level", env: "HOLZKUBE_MANAGER_LOG_LEVEL", envVal: "warn",
			flagArg: "--log-level=debug",
			wantEnv: "WARN", want: "DEBUG",
			get: func(c Config) string { return c.LogLevel.String() },
		},
		{
			// Dry-run. The safety mode is only worth having if an operator can
			// be sure which way round it is, so its precedence is asserted like
			// every other option's rather than assumed to follow.
			option: "dry-run", env: "HOLZKUBE_MANAGER_DRY_RUN", envVal: "true",
			flagArg: "--dry-run=false",
			wantEnv: "true", want: "false",
			get: func(c Config) string { return strconv.FormatBool(c.DryRun) },
		},
	}

	for _, tc := range cases {
		t.Run(tc.option, func(t *testing.T) {
			env := map[string]string{tc.env: tc.envVal}

			envOnly := load(t, nil, env)
			if got := tc.get(envOnly); got != tc.wantEnv {
				t.Errorf("with only the environment set: %q, want %q", got, tc.wantEnv)
			}
			if got := envOnly.Origin(tc.option); got != OriginEnv {
				t.Errorf("origin = %q, want %q", got, OriginEnv)
			}

			both := load(t, []string{tc.flagArg}, env)
			if got := tc.get(both); got != tc.want {
				t.Errorf("with flag and environment set: %q, want the flag value %q", got, tc.want)
			}
			if got := both.Origin(tc.option); got != OriginFlag {
				t.Errorf("origin = %q, want %q", got, OriginFlag)
			}
		})
	}
}

// The data directory has three layers rather than two, because XDG_DATA_HOME is
// not a holzkube-manager variable and must lose to one.
func TestDataDirPrecedence(t *testing.T) {
	xdg := map[string]string{"XDG_DATA_HOME": "/xdg"}

	if got := load(t, nil, xdg).DataDir; got != filepath.Join("/xdg", "holzkube-manager") {
		t.Errorf("XDG_DATA_HOME ignored: %q", got)
	}

	withEnv := map[string]string{"XDG_DATA_HOME": "/xdg", "HOLZKUBE_MANAGER_DATA_DIR": "/env"}
	if got := load(t, nil, withEnv).DataDir; got != "/env" {
		t.Errorf("HOLZKUBE_MANAGER_DATA_DIR did not beat XDG_DATA_HOME: %q", got)
	}

	cfg := load(t, []string{"--data-dir=/flag"}, withEnv)
	if cfg.DataDir != "/flag" {
		t.Errorf("--data-dir did not beat the environment: %q", cfg.DataDir)
	}
	if got := cfg.Origin("data-dir"); got != OriginFlag {
		t.Errorf("origin = %q, want %q", got, OriginFlag)
	}
}

// Every option is reachable from a flag and from a HOLZKUBE_MANAGER_ variable. The test
// value table is checked against the option table, so a new option that forgets
// either half fails here rather than in production.
func TestEveryOptionIsSettableByFlagAndByEnvironment(t *testing.T) {
	values := map[string]string{
		"listen":                  "127.0.0.1:9443",
		"allowed-hosts":           "manager.example.com,192.168.1.10",
		"sso-only-hosts":          "manager.example.com",
		"show-local-sign-in":      "true",
		"trusted-proxy":           "192.0.2.1/32,2001:db8::/64",
		"data-dir":                "/data",
		"update-status-file":      "/run/holzkube-manager-update/status.json",
		"tls-cert":                "/tls/cert.pem",
		"tls-key":                 "/tls/key.pem",
		"insecure-http":           "true",
		"dry-run":                 "true",
		"allow-prerelease":        "true",
		"image-factory":           "https://factory.internal.example.com",
		"sudo-window":             "7m0s",
		"session-lifetime":        "48h0m0s",
		"oidc-issuer":             "https://idp.example.com/application/o/holzkube-manager/",
		"oidc-client-id":          "holzkube-manager",
		"oidc-client-secret":      "s3cret",
		"oidc-client-secret-file": "/run/credentials/oidc-client-secret",
		"log-level":               "debug",
	}

	// --oidc-client-secret and --oidc-client-secret-file are refused together,
	// so the one load that sets everything at once cannot carry both. The file
	// form keeps its entry above -- a new option must still fail the count
	// below -- and is exercised on its own in TestClientSecretFile.
	notInCombinedLoad := map[string]bool{"oidc-client-secret-file": true}

	table := optionTable("")
	if len(values) != len(table) {
		t.Fatalf("the test value table covers %d options, the option table has %d", len(values), len(table))
	}

	var args []string
	env := map[string]string{}
	for _, o := range table {
		v, ok := values[o.name]
		if !ok {
			t.Fatalf("option %q has no test value; add one", o.name)
		}
		if o.env == "" {
			t.Errorf("option %q has no environment variable", o.name)
		}
		if !strings.Contains(o.usage, EnvPrefix+o.env) {
			t.Errorf("usage of %q does not name %s%s", o.name, EnvPrefix, o.env)
		}
		if notInCombinedLoad[o.name] {
			continue
		}
		args = append(args, "--"+o.name+"="+v)
		env[EnvPrefix+o.env] = v
	}

	fromEnv := load(t, nil, env)
	fromFlags := load(t, args, nil)

	for _, o := range table {
		if notInCombinedLoad[o.name] {
			continue
		}
		// A secret option is set like any other but must never render its
		// value: display is what the startup log and the help output print.
		want := values[o.name]
		if o.secret {
			want = redacted
		}
		if got := o.display(fromEnv); got != want {
			t.Errorf("%s from the environment = %q, want %q", o.name, got, want)
		}
		if got := fromEnv.Origin(o.name); got != OriginEnv {
			t.Errorf("%s origin = %q, want %q", o.name, got, OriginEnv)
		}
		if got := o.display(fromFlags); got != want {
			t.Errorf("%s from a flag = %q, want %q", o.name, got, want)
		}
		if got := fromFlags.Origin(o.name); got != OriginFlag {
			t.Errorf("%s origin = %q, want %q", o.name, got, OriginFlag)
		}
	}

	// The redaction above is only meaningful if the value really did arrive.
	if fromEnv.OIDCClientSecret != values["oidc-client-secret"] {
		t.Errorf("the client secret was redacted in display but also not stored: %q", fromEnv.OIDCClientSecret)
	}
}

// A value that does not parse aborts the start. Falling back to the default
// would run the server with a configuration the operator did not ask for and
// believes is in force.
func TestUnparsableValueAbortsAndNamesOptionAndOrigin(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		env      map[string]string
		contains []string
	}{
		{
			name:     "duration without a unit from the environment",
			env:      map[string]string{"HOLZKUBE_MANAGER_SUDO_WINDOW": "5"},
			contains: []string{"sudo-window", "HOLZKUBE_MANAGER_SUDO_WINDOW", `"5"`},
		},
		{
			name:     "duration without a unit from a flag",
			args:     []string{"--session-lifetime=24"},
			contains: []string{"session-lifetime", "flag", `"24"`},
		},
		{
			// An operator setting this to mean "always re-ask" used to get a
			// five-minute window, with the startup log reporting the 0 that was
			// not in force.
			name:     "a sudo window of zero",
			env:      map[string]string{"HOLZKUBE_MANAGER_SUDO_WINDOW": "0s"},
			contains: []string{"sudo-window", "HOLZKUBE_MANAGER_SUDO_WINDOW", `"0s"`},
		},
		{
			name:     "a negative sudo window",
			args:     []string{"--sudo-window=-1m"},
			contains: []string{"sudo-window", "flag", `"-1m"`},
		},
		{
			name:     "a sudo window longer than a session",
			args:     []string{"--sudo-window=48h"},
			contains: []string{"sudo-window", "flag", `"48h"`},
		},
		{
			name:     "unknown log level",
			env:      map[string]string{"HOLZKUBE_MANAGER_LOG_LEVEL": "chatty"},
			contains: []string{"log-level", "HOLZKUBE_MANAGER_LOG_LEVEL", `"chatty"`},
		},
		{
			name:     "listen address without a port",
			args:     []string{"--listen=127.0.0.1"},
			contains: []string{"listen", "flag", `"127.0.0.1"`},
		},
		{
			name:     "boolean that is not a boolean",
			env:      map[string]string{"HOLZKUBE_MANAGER_INSECURE_HTTP": "maybe"},
			contains: []string{"insecure-http", "HOLZKUBE_MANAGER_INSECURE_HTTP", `"maybe"`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadWith(tc.args, envFrom(tc.env), testHome)
			if err == nil {
				t.Fatal("bad value accepted")
			}
			for _, want := range tc.contains {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}

// Half a TLS pair is a configuration mistake, not a reason to generate one:
// silently self-signing would leave the operator believing their certificate is
// in force.
func TestHalfATLSPairIsRefused(t *testing.T) {
	_, err := LoadWith([]string{"--tls-cert=/tls/cert.pem"}, envFrom(nil), testHome)
	if err == nil {
		t.Fatal("--tls-cert without --tls-key was accepted")
	}
	if !strings.Contains(err.Error(), "tls-key") {
		t.Errorf("error %q does not name the missing counterpart --tls-key", err)
	}

	_, err = LoadWith([]string{"--tls-key=/tls/key.pem"}, envFrom(nil), testHome)
	if err == nil {
		t.Fatal("--tls-key without --tls-cert was accepted")
	}
	if !strings.Contains(err.Error(), "tls-cert") {
		t.Errorf("error %q does not name the missing counterpart --tls-cert", err)
	}
}

func logRecords(t *testing.T, cfg Config) []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cfg.LogEffective(logger)

	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q is not JSON: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

// One line per option, with the effective value and where it came from. A
// misconfiguration is then visible at start rather than in the failure it
// eventually causes.
func TestLogEffectiveLogsEveryOptionExactlyOnce(t *testing.T) {
	cfg := load(t, []string{"--sudo-window=9m"}, map[string]string{"HOLZKUBE_MANAGER_LISTEN": "127.0.0.1:9443"})

	seen := map[string]int{}
	for _, rec := range logRecords(t, cfg) {
		name, ok := rec["option"].(string)
		if !ok {
			continue
		}
		seen[name]++
		if _, ok := rec["value"]; !ok {
			t.Errorf("option %s logged without a value", name)
		}
		if _, ok := rec["origin"]; !ok {
			t.Errorf("option %s logged without an origin", name)
		}
	}

	for _, o := range optionTable("") {
		switch seen[o.name] {
		case 1:
		case 0:
			t.Errorf("option %s never appears in the startup log", o.name)
		default:
			t.Errorf("option %s appears %d times in the startup log", o.name, seen[o.name])
		}
	}

	for _, rec := range logRecords(t, cfg) {
		if rec["option"] == "listen" {
			if rec["value"] != "127.0.0.1:9443" || rec["origin"] != string(OriginEnv) {
				t.Errorf("listen logged as %v from %v", rec["value"], rec["origin"])
			}
		}
		if rec["option"] == "sudo-window" {
			if rec["value"] != "9m0s" || rec["origin"] != string(OriginFlag) {
				t.Errorf("sudo-window logged as %v from %v", rec["value"], rec["origin"])
			}
		}
	}
}

// No option carries a secret today -- TLS material is referenced by path, and
// the path is what gets logged. The rule is enforced at the renderer so that the
// first option that does carry one cannot leak by omission.
func TestSecretOptionsAreNeverRenderedInCleartext(t *testing.T) {
	cfg := load(t, []string{"--tls-cert=/tls/cert.pem", "--tls-key=/tls/key.pem"}, nil)

	secret := option{
		name:   "token",
		secret: true,
		render: func(Config) string { return "hunter2" },
	}
	if got := secret.display(cfg); strings.Contains(got, "hunter2") {
		t.Fatalf("a secret option rendered as %q", got)
	}

	for _, rec := range logRecords(t, cfg) {
		if rec["option"] == "tls-key" && rec["value"] != "/tls/key.pem" {
			t.Errorf("tls-key logged as %v, want the path", rec["value"])
		}
	}
}

// A wildcard bind is a legitimate choice and is not refused -- but it is never
// silent.
func TestBindBeyondLoopbackIsWarned(t *testing.T) {
	warnings := func(cfg Config) []string {
		var out []string
		for _, rec := range logRecords(t, cfg) {
			if msg, ok := rec["msg"].(string); ok && rec["level"] == "WARN" {
				out = append(out, msg)
			}
		}
		return out
	}

	if got := warnings(load(t, nil, nil)); len(got) != 0 {
		t.Errorf("the loopback default warned: %v", got)
	}
	if got := warnings(load(t, []string{"--listen=[::1]:8443"}, nil)); len(got) != 0 {
		t.Errorf("an IPv6 loopback bind warned: %v", got)
	}

	// Dry-run is warned about too, and the line says what the mode
	// does rather than only naming it. An operator who reads "dry-run: true"
	// and an operator who reads "no mutation will reach any node" are in
	// different states of knowledge, and only the second one is safe.
	if got := warnings(load(t, []string{"--dry-run"}, nil)); len(got) == 0 {
		t.Error("starting with --dry-run produced no warning")
	} else if !strings.Contains(strings.Join(got, " "), "node") {
		t.Errorf("the dry-run warning %v does not say what the mode does to node calls", got)
	}

	for _, listen := range []string{"0.0.0.0:8443", ":8443", "192.168.1.10:8443", "[::]:8443"} {
		got := warnings(load(t, []string{"--listen=" + listen}, nil))
		if len(got) == 0 {
			t.Errorf("binding %s produced no warning", listen)
		}
	}
}

func TestIsLoopback(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:8443": true,
		"127.0.0.53:80":  true,
		"[::1]:8443":     true,
		"localhost:8443": true,
		"LocalHost:8443": true,
		"0.0.0.0:8443":   false,
		":8443":          false,
		"[::]:8443":      false,
		"192.168.1.10:1": false,
		"example.com:80": false,
	}
	for listen, want := range cases {
		got, err := IsLoopback(listen)
		if err != nil {
			t.Fatalf("IsLoopback(%q): %v", listen, err)
		}
		if got != want {
			t.Errorf("IsLoopback(%q) = %v, want %v", listen, got, want)
		}
	}
}

func TestHelpAndVersionAreSentinels(t *testing.T) {
	if _, err := LoadWith([]string{"--help"}, envFrom(nil), testHome); !errors.Is(err, ErrHelp) {
		t.Errorf("--help returned %v, want ErrHelp", err)
	}
	if _, err := LoadWith([]string{"--version"}, envFrom(nil), testHome); !errors.Is(err, ErrVersion) {
		t.Errorf("--version returned %v, want ErrVersion", err)
	}

	var buf bytes.Buffer
	Usage(&buf)
	for _, o := range optionTable("") {
		if !strings.Contains(buf.String(), "-"+o.name) {
			t.Errorf("usage does not mention --%s", o.name)
		}
		if !strings.Contains(buf.String(), EnvPrefix+o.env) {
			t.Errorf("usage does not mention %s%s", EnvPrefix, o.env)
		}
	}
}

// A systemd unit file is world-readable, so the deployed form of the client
// secret is a file reference rather than a value. The two forms are refused
// together: with both set, the startup log names one origin while the process
// authenticates with the other.
func TestClientSecretFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret")
	// The trailing newline is what every editor and `echo` writes, and a secret
	// one byte off fails at the token endpoint without naming the byte.
	if err := os.WriteFile(path, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	base := []string{
		"--oidc-issuer=https://idp.example.com/application/o/holzkube-manager/",
		"--oidc-client-id=holzkube-manager",
	}

	t.Run("from a flag", func(t *testing.T) {
		cfg := load(t, append(base, "--oidc-client-secret-file="+path), nil)
		if cfg.OIDCClientSecret != "s3cret" {
			t.Errorf("OIDCClientSecret = %q, want the file contents without the newline", cfg.OIDCClientSecret)
		}
		if !cfg.OIDCEnabled() {
			t.Error("OIDCEnabled() is false although issuer, client and secret are all set")
		}
	})

	t.Run("from the environment", func(t *testing.T) {
		cfg := load(t, base, map[string]string{"HOLZKUBE_MANAGER_OIDC_CLIENT_SECRET_FILE": path})
		if cfg.OIDCClientSecret != "s3cret" {
			t.Errorf("OIDCClientSecret = %q, want the file contents", cfg.OIDCClientSecret)
		}
	})

	t.Run("both forms are refused", func(t *testing.T) {
		_, err := LoadWith(append(base, "--oidc-client-secret=other", "--oidc-client-secret-file="+path),
			envFrom(nil), testHome)
		if err == nil {
			t.Fatal("both forms were accepted; the effective secret is then ambiguous")
		}
		for _, want := range []string{"oidc-client-secret", "oidc-client-secret-file"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error does not name %s: %v", want, err)
			}
		}
	})

	t.Run("a missing file aborts the start", func(t *testing.T) {
		if _, err := LoadWith(append(base, "--oidc-client-secret-file="+filepath.Join(dir, "absent")),
			envFrom(nil), testHome); err == nil {
			t.Fatal("a missing secret file was accepted; the server would start unable to authenticate anyone")
		}
	})

	t.Run("an empty file aborts the start", func(t *testing.T) {
		empty := filepath.Join(dir, "empty")
		if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadWith(append(base, "--oidc-client-secret-file="+empty), envFrom(nil), testHome); err == nil {
			t.Fatal("an empty secret file was accepted")
		}
	})
}

// The identity provider is all three values or none. A partial set otherwise
// fails at the first login attempt, which is the worst moment to discover it.
func TestHalfConfiguredProviderIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		contains []string
	}{
		{
			name:     "issuer without client",
			args:     []string{"--oidc-issuer=https://idp.example.com/"},
			contains: []string{"--oidc-client-id", "--oidc-client-secret"},
		},
		{
			name: "client without secret",
			args: []string{
				"--oidc-issuer=https://idp.example.com/",
				"--oidc-client-id=holzkube-manager",
			},
			contains: []string{"--oidc-client-secret"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadWith(tc.args, envFrom(nil), testHome)
			if err == nil {
				t.Fatal("a half configured provider was accepted")
			}
			for _, want := range tc.contains {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error does not name %s: %v", want, err)
				}
			}
		})
	}

	// None of the three is a valid configuration: it means local password only.
	cfg := load(t, nil, nil)
	if cfg.OIDCEnabled() {
		t.Error("OIDCEnabled() is true with nothing configured")
	}
}

// An SSO-only host with no provider configured has no way in at all. Refusing
// at start is the difference between a message and a lockout.
func TestSSOOnlyWithoutProviderIsRefused(t *testing.T) {
	_, err := LoadWith([]string{"--sso-only-hosts=manager.example.com"}, envFrom(nil), testHome)
	if err == nil {
		t.Fatal("an SSO-only host was accepted without an identity provider")
	}
	if !strings.Contains(err.Error(), "manager.example.com") {
		t.Errorf("error does not name the host: %v", err)
	}
}

// The host lists are normalised on the way in, so that the comparison against a
// Host header is a plain lookup rather than a parse at every request.
func TestHostListsAreNormalised(t *testing.T) {
	cfg := load(t, []string{"--allowed-hosts= Manager.Example.COM , [::1]:8443 ,,192.168.1.10:8443 "}, nil)

	want := []string{"manager.example.com", "::1", "192.168.1.10"}
	if len(cfg.AllowedHosts) != len(want) {
		t.Fatalf("AllowedHosts = %v, want %v", cfg.AllowedHosts, want)
	}
	for i, w := range want {
		if cfg.AllowedHosts[i] != w {
			t.Errorf("AllowedHosts[%d] = %q, want %q", i, cfg.AllowedHosts[i], w)
		}
	}

	// Duplicates that differ only by case or port collapse to one entry.
	if got := load(t, []string{"--allowed-hosts=a.example.com,A.example.com:8443"}, nil).AllowedHosts; len(got) != 1 {
		t.Errorf("AllowedHosts = %v, want one entry", got)
	}
}

// A URL pasted where a host belongs is refused rather than trimmed. Keeping the
// part that happens to parse would admit a host the operator did not name.
func TestHostListRefusesURLs(t *testing.T) {
	for _, raw := range []string{
		"https://manager.example.com",
		"manager.example.com/callback",
		"manager.example.com other.example.com",
	} {
		if _, err := LoadWith([]string{"--allowed-hosts=" + raw}, envFrom(nil), testHome); err == nil {
			t.Errorf("--allowed-hosts=%q was accepted", raw)
		}
	}
}

// IsSSOOnly compares by the same rule middleware.AllowHosts uses, so a Host
// header carrying a port still matches a configured bare name.
func TestIsSSOOnlyMatchesHostHeaderForms(t *testing.T) {
	cfg := load(t, []string{
		"--oidc-issuer=https://idp.example.com/",
		"--oidc-client-id=holzkube-manager",
		"--oidc-client-secret=s3cret",
		"--sso-only-hosts=manager.example.com",
	}, nil)

	for _, host := range []string{"manager.example.com", "manager.example.com:443", "Manager.Example.com"} {
		if !cfg.IsSSOOnly(host) {
			t.Errorf("IsSSOOnly(%q) = false, want true", host)
		}
	}
	for _, host := range []string{"192.168.1.10:8443", "localhost", ""} {
		if cfg.IsSSOOnly(host) {
			t.Errorf("IsSSOOnly(%q) = true, want false", host)
		}
	}
}

// A plaintext issuer can be substituted in transit, which makes every token it
// vouches for worthless. Loopback is the one exception, for a provider on the
// same host.
func TestIssuerMustBeHTTPS(t *testing.T) {
	base := []string{"--oidc-client-id=holzkube-manager", "--oidc-client-secret=s3cret"}

	if _, err := LoadWith(append(base, "--oidc-issuer=http://idp.example.com/"), envFrom(nil), testHome); err == nil {
		t.Error("a plaintext issuer was accepted")
	}
	if _, err := LoadWith(append(base, "--oidc-issuer=idp.example.com"), envFrom(nil), testHome); err == nil {
		t.Error("an issuer without a scheme was accepted")
	}
	if _, err := LoadWith(append(base, "--oidc-issuer=http://127.0.0.1:9000/"), envFrom(nil), testHome); err != nil {
		t.Errorf("a loopback issuer was refused: %v", err)
	}
}

// TestTheImageFactoryDefaultIsTheOneImagefactoryPublishes keeps the two
// spellings of one string from drifting.
//
// The option table cannot import internal/imagefactory -- that would put the
// Factory client in the dependency graph of every binary that reads a
// configuration -- so the default is spelled here as a literal. A test is what
// makes the duplication safe, and it imports the package precisely because a
// test is allowed to.
func TestTheImageFactoryDefaultIsTheOneImagefactoryPublishes(t *testing.T) {
	cfg := load(t, nil, nil)
	if cfg.ImageFactoryURL != imagefactory.DefaultBaseURL {
		t.Errorf("the default Image Factory is %q, but imagefactory.DefaultBaseURL is %q",
			cfg.ImageFactoryURL, imagefactory.DefaultBaseURL)
	}
}

// TestUpdateStatusFileMustBeAbsolute: the daemon reads the file through an
// fs.FS rooted at "/", where a relative path would silently mean something
// other than what the operator typed.
func TestUpdateStatusFileMustBeAbsolute(t *testing.T) {
	for _, tc := range []struct {
		args []string
		env  map[string]string
	}{
		{args: []string{"--update-status-file=relative/status.json"}},
		{env: map[string]string{"HOLZKUBE_MANAGER_UPDATE_STATUS_FILE": "status.json"}},
	} {
		_, err := LoadWith(tc.args, envFrom(tc.env), testHome)
		if err == nil {
			t.Errorf("%v %v: a relative update status path was accepted", tc.args, tc.env)
			continue
		}
		for _, want := range []string{"update-status-file", "must be an absolute path"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not contain %q", err, want)
			}
		}
	}

	cfg := load(t, []string{"--update-status-file=/srv/update//status.json"}, nil)
	if cfg.UpdateStatusFile != "/srv/update/status.json" {
		t.Errorf("UpdateStatusFile = %q, want the cleaned path", cfg.UpdateStatusFile)
	}
}

// TestUpdateStatusDefaultMatchesTheScript keeps the daemon's default reading
// where the update script writes. They are two files in two languages, and a
// drift between them would show "Not recorded" forever on a machine whose
// script records every run.
func TestUpdateStatusDefaultMatchesTheScript(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "holzkube-manager-update.sh"))
	if err != nil {
		t.Fatalf("read the update script: %v", err)
	}
	const marker = "HOLZKUBE_MANAGER_UPDATE_STATUS_DIR:-"
	_, rest, found := strings.Cut(string(raw), "STATUS_DIR=${"+marker)
	if !found {
		t.Fatalf("the update script has no STATUS_DIR=${%s...} default", marker)
	}
	scriptDir, _, found := strings.Cut(rest, "}")
	if !found || scriptDir == "" {
		t.Fatalf("could not read the script's STATUS_DIR default from %q", rest[:min(len(rest), 80)])
	}

	cfg := load(t, nil, nil)
	if got := filepath.Dir(cfg.UpdateStatusFile); got != scriptDir {
		t.Errorf("the daemon reads the update status in %s, the script writes it in %s", got, scriptDir)
	}
	if cfg.UpdateStatusFile != updatestatus.DefaultPath {
		t.Errorf("the default is %q, updatestatus.DefaultPath is %q", cfg.UpdateStatusFile, updatestatus.DefaultPath)
	}
}

// A proxy is named by address or by range, and nothing else.
func TestTrustedProxy(t *testing.T) {
	t.Parallel()

	cfg, err := LoadWith(nil, envFrom(nil), testHome)
	if err != nil || len(cfg.TrustedProxies) != 0 {
		t.Fatalf("default = %v, %v; want none", cfg.TrustedProxies, err)
	}
	cfg, err = LoadWith([]string{"--trusted-proxy=127.0.0.1, 10.1.0.7/24,::1"}, envFrom(nil), testHome)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(cfg.TrustedProxies); got != "[127.0.0.1/32 10.1.0.0/24 ::1/128]" {
		t.Errorf("proxies = %s", got)
	}
	// A range that holds everybody makes the header the caller's choice again.
	for _, bad := range []string{"proxy.example.com", "0.0.0.0/0", "::/0", "10.0.0.1:443"} {
		if _, err := LoadWith([]string{"--trusted-proxy=" + bad}, envFrom(nil), testHome); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
