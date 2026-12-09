package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestDiscoverOpenCodeV2Models(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	// Schema-shaped fixture for OpenCode 2.0.32 (843a6c514e60):
	// packages/schema/src/model.ts and Location.response in location.ts.
	fixture, err := os.ReadFile("testdata/opencode_v2_models.json")
	if err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(t.TempDir(), "opencode")
	writeTestExecutable(t, fake, []byte(fmt.Sprintf(`#!/bin/sh
case "$1" in
 --version) echo 'opencode v2.0.32' ;;
 serve) echo 'server listening on http://127.0.0.1:1'; exec sleep 30 ;;
 api) cat <<'JSON'
%s
JSON
 ;;
 models)
  if [ "$2" = "--verbose" ]; then
   echo 'Unrecognized flag: --verbose in command opencode models' >&2
   exit 1
  fi
  printf 'opencode-go/deepseek-v4.1-flash\nopencode-go/plain\n'
 ;;
 *) exit 1 ;;
esac
`, fixture)))
	catalog, err := ListModels(t.Context(), "opencode", Command{Path: fake})
	if err != nil {
		t.Fatal(err)
	}
	models := catalog.Models
	if len(models) != 2 {
		t.Fatalf("models = %+v", models)
	}
	if models[0].Thinking == nil {
		t.Fatal("structured discovery lost reasoning variants")
	}
	if models[1].Thinking != nil {
		t.Fatalf("plain model acquired thinking: %+v", models[1])
	}
}

func TestParseOpenCodeV2Models(t *testing.T) {
	fixture, err := os.ReadFile("testdata/opencode_v2_models.json")
	if err != nil {
		t.Fatal(err)
	}
	models := parseOpenCodeV2Models(fixture)
	want := []Model{
		{ID: "opencode-go/deepseek-v4.1-flash", Label: "opencode-go/deepseek-v4.1-flash", Provider: "opencode-go",
			Thinking: &ModelThinking{SupportedLevels: []ThinkingLevel{
				{Value: "low", Label: "Low"}, {Value: "high", Label: "High"}, {Value: "fast-mode", Label: "Fast Mode"},
			}}},
		{ID: "opencode-go/plain", Label: "opencode-go/plain", Provider: "opencode-go"},
	}
	if !reflect.DeepEqual(models, want) {
		t.Fatalf("models = %#v, want %#v", models, want)
	}
	// No default is advertised by the API. Preserve runtime-native variant IDs
	// through the daemon/UI wire format and the existing v2 argument helper.
	raw, err := json.Marshal(models)
	if err != nil {
		t.Fatal(err)
	}
	var roundTrip []Model
	if err := json.Unmarshal(raw, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(roundTrip, want) {
		t.Fatalf("catalog wire round trip = %+v", roundTrip)
	}
	for _, level := range roundTrip[0].Thinking.SupportedLevels {
		if !IsKnownThinkingValue("opencode", level.Value) {
			t.Fatalf("API would reject variant %q for persistence", level.Value)
		}
		valid, err := ValidateThinkingLevelWith(func() (Catalog, error) {
			return Catalog{Models: roundTrip}, nil
		}, "opencode", roundTrip[0].ID, level.Value)
		if err != nil || !valid {
			t.Fatalf("execution guard dropped variant %q: valid=%v, err=%v", level.Value, valid, err)
		}
		arg, ok := opencodeModelArg(roundTrip[0].ID, level.Value)
		if !ok || arg != roundTrip[0].ID+"#"+level.Value {
			t.Fatalf("variant %q did not reach model argument: %q", level.Value, arg)
		}
	}
}

func TestParseOpenCodeV2ModelsInvalidAndEmpty(t *testing.T) {
	for _, input := range []string{
		``, `not json`, `{"data":`, `[]`, `{}`, `null`,
		`{"data":null}`, `{"data":[]}`, `{"error":"unavailable"}`,
		`{"data":[{"id":"missing-provider"},{"providerID":"missing-model"}]}`,
		`{"data":[{"id":"m","providerID":"p","variants":{"high":{}}}]}`,
	} {
		t.Run(input, func(t *testing.T) {
			if got := parseOpenCodeV2Models([]byte(input)); len(got) != 0 {
				t.Fatalf("invalid/empty response produced models: %+v", got)
			}
		})
	}
	models := parseOpenCodeV2Models([]byte(`{"data":[
		{"providerID":"p","id":"m","variants":[{"id":""},{"id":"custom"},{"id":"custom"}]},
		{"providerID":"p","id":"m","variants":[]},
		{"providerID":"p","id":"plain","variants":[{"id":""}]}
	]}`))
	if len(models) != 2 || models[0].Thinking == nil ||
		!reflect.DeepEqual(models[0].Thinking.SupportedLevels, []ThinkingLevel{{Value: "custom", Label: "Custom"}}) ||
		models[1].Thinking != nil {
		t.Fatalf("duplicate/empty variants: %+v", models)
	}
}

func TestDiscoverOpenCodeModelContractsAndFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	for _, tc := range []struct {
		name, version, api, apiExit, verbose, wantCalls string
		wantThinking                                    bool
	}{
		{"v1 metadata", "1.18.31", "", "1", "valid", "--version\nmodels --verbose\n", true},
		{"unknown version keeps v1", "nightly", "", "1", "valid", "--version\nmodels --verbose\n", true},
		{"version probe fails keeps v1", "", "", "1", "valid", "--version\nmodels --verbose\n", true},
		{"v1 partial output", "1.18.31", "", "1", "partial", "--version\nmodels --verbose\n", true},
		{"v2 malformed", "opencode v2.0.32", "{broken", "0", "", "--version\nserve\napi\nmodels\n", false},
		{"v2 empty", "opencode v2.0.32", `{"location":{"directory":"/tmp"},"data":[]}`, "0", "", "--version\nserve\napi\nmodels\n", false},
		{"v2 failure", "opencode v2.0.32", `{"data":[{"providerID":"p","id":"m","variants":[{"id":"high"}]}]}`, "1", "", "--version\nserve\napi\nmodels\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setOpenCodeV2SettleBudget(t, 300*time.Millisecond)
			dir := t.TempDir()
			trace := filepath.Join(dir, "trace")
			t.Setenv("OPENCODE_TEST_TRACE", trace)
			fake := filepath.Join(dir, "opencode")
			writeTestExecutable(t, fake, []byte(fmt.Sprintf(`#!/bin/sh
case "$1" in
 --version)
  echo '--version' >> "$OPENCODE_TEST_TRACE"
  version='%s'
  [ -n "$version" ] || exit 1
  echo "$version"
  ;;
 serve)
  echo serve >> "$OPENCODE_TEST_TRACE"
  echo 'server listening on http://127.0.0.1:1'
  exec sleep 30
  ;;
 api)
  echo api >> "$OPENCODE_TEST_TRACE"
  echo '%s'
  exit %s
  ;;
 models)
  echo "$*" >> "$OPENCODE_TEST_TRACE"
  if [ "$2" = "--verbose" ]; then
   [ '%s' = '' ] && exit 1
   printf 'p/m\n{"reasoning":true,"variants":{"high":{}}}\n'
   [ '%s' = partial ] && exit 1
  else
   echo p/m
  fi
  exit 0
  ;;
 *) exit 1 ;;
esac
`, tc.version, tc.api, tc.apiExit, tc.verbose, tc.verbose)))
			catalog, err := ListModels(t.Context(), "opencode", Command{Path: fake})
			models := catalog.Models
			if err != nil || len(models) != 1 || models[0].ID != "p/m" ||
				(models[0].Thinking != nil) != tc.wantThinking {
				t.Fatalf("models = %+v, err = %v", models, err)
			}
			raw, err := os.ReadFile(trace)
			// An unusable v2 answer is polled until the settle budget ends;
			// count the polling as one call.
			raw = []byte(collapseRepeatedLines(string(raw)))
			if err != nil || string(raw) != tc.wantCalls {
				t.Fatalf("calls = %q, want %q (err=%v)", raw, tc.wantCalls, err)
			}
		})
	}
}

func TestDiscoverOpenCodeV2ModelsPreservesProfileAndLocation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	for _, connection := range [][]string{nil, {"--server", "http://localhost:4567"}, {"--server=http://localhost:4567"}, {"--standalone"}} {
		t.Run(strings.Join(connection, " "), func(t *testing.T) {
			dir := t.TempDir()
			trace := filepath.Join(dir, "trace")
			t.Setenv("OPENCODE_TEST_TRACE", trace)
			t.Setenv("OPENCODE_TEST_PROFILE", "profile-environment")
			// An explicit server's password comes from the daemon's own
			// environment; the private server gets a fresh one.
			t.Setenv("OPENCODE_PASSWORD", "")
			fake := filepath.Join(dir, "wrapper")
			writeTestExecutable(t, fake, []byte(`#!/bin/sh
all="$*"
[ "$1" = profile ] && [ "$2" = test ] || exit 1
shift 2
case "$1" in
 --server) shift 2 ;;
 --server=*|--standalone) shift ;;
esac
[ "$OPENCODE_TEST_PROFILE" = profile-environment ] || exit 1
if [ "$1" = "--version" ]; then echo 'opencode v2.0.32'; exit 0; fi
if [ "$1" = serve ]; then
 echo "$all" >> "$OPENCODE_TEST_TRACE.serve"
 [ -n "$OPENCODE_PASSWORD" ] || exit 1
 echo 'server listening on http://127.0.0.1:1'
 exec sleep 30
fi
[ "$1" = api ] || exit 1
printf '%s\n' "$@" > "$OPENCODE_TEST_TRACE"
printf 'password=%s\n' "${OPENCODE_PASSWORD:+set}" >> "$OPENCODE_TEST_TRACE"
echo '{"location":{"directory":"/unused"},"data":[{"providerID":"p","id":"m","variants":[{"id":"high"}]}]}'
`))
			prefix := append([]string{"profile", "test"}, connection...)
			catalog, err := ListModels(t.Context(), "opencode", NewCommand(fake, prefix))
			models := catalog.Models
			if err != nil || len(models) != 1 || models[0].Thinking == nil {
				t.Fatalf("profile discovery = %+v, %v", models, err)
			}
			raw, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			args := strings.Split(strings.TrimSpace(string(raw)), "\n")
			cwd, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"api", "GET", "/api/model?" + url.Values{"location[directory]": {cwd}}.Encode()}
			if server, _ := opencodeConnectionFromArgs(connection); server == "" {
				// No server selected (or --standalone): discovery runs its own
				// private server and asks it with that server's password.
				want = append(want, "--server", "http://127.0.0.1:1", "password=set")
			} else {
				want = append(want, "password=")
			}
			if !reflect.DeepEqual(args, want) {
				t.Fatalf("API args = %q, want %q", args, want)
			}
			serves, _ := os.ReadFile(trace + ".serve")
			wantServe := ""
			if server, _ := opencodeConnectionFromArgs(connection); server == "" {
				// serve takes no connection flag: the private server must get neither.
				wantServe = "profile test serve --hostname 127.0.0.1 --port 0\n"
			}
			if string(serves) != wantServe {
				t.Fatalf("serve launches = %q, want %q", serves, wantServe)
			}
			if !reflect.DeepEqual(prefix, append([]string{"profile", "test"}, connection...)) {
				t.Fatal("discovery mutated runtime prefix")
			}
		})
	}
}

func TestDiscoverOpenCodeV2ModelsDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	for _, hangAt := range []string{"version", "serve", "api"} {
		t.Run(hangAt, func(t *testing.T) {
			dir := t.TempDir()
			trace := filepath.Join(dir, "trace")
			t.Setenv("OPENCODE_TEST_TRACE", trace)
			fake := filepath.Join(dir, "opencode")
			writeTestExecutable(t, fake, []byte(fmt.Sprintf(`#!/bin/sh
hang='%s'
echo "$1" >> "$OPENCODE_TEST_TRACE"
case "$1" in
 --version)
  [ "$hang" = version ] && exec sleep 30
  echo 'opencode v2.0.32'
  ;;
 serve)
  [ "$hang" = serve ] || echo 'server listening on http://127.0.0.1:1'
  exec sleep 30
  ;;
 *) exec sleep 30 ;;
esac
`, hangAt)))
			// Long enough for the fixture to reach the command that hangs on a
			// slow runner, far below the 30 s the hang would otherwise take.
			ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			defer cancel()
			start := time.Now()
			catalog, err := ListModels(ctx, "opencode", Command{Path: fake})
			if err != nil || len(catalog.Models) != 0 {
				t.Fatalf("timed-out discovery = %+v, %v", catalog, err)
			}
			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Fatalf("discovery exceeded caller deadline: %v", elapsed)
			}
			raw, _ := os.ReadFile(trace)
			if want := map[string]string{"version": "--version", "serve": "serve", "api": "api"}[hangAt]; !strings.Contains(string(raw), want+"\n") {
				t.Fatalf("hang at %s never reached; calls = %q", hangAt, raw)
			}
		})
	}
}

func TestDiscoverOpenCodeModelsWithCanceledContext(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "started")
	t.Setenv("OPENCODE_TEST_TRACE", marker)
	fake := filepath.Join(dir, "opencode")
	writeTestExecutable(t, fake, []byte(`#!/bin/sh
: > "$OPENCODE_TEST_TRACE"
echo 'p/m'
`))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	catalog, err := ListModels(ctx, "opencode", Command{Path: fake})
	if err != nil || len(catalog.Models) != 0 {
		t.Fatalf("canceled discovery = %+v, %v", catalog, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("canceled discovery started a subprocess or marker check failed: %v", err)
	}
}

func setOpenCodeV2SettleBudget(t *testing.T, budget time.Duration) {
	t.Helper()
	previous := opencodeV2SettleBudget
	opencodeV2SettleBudget = budget
	t.Cleanup(func() { opencodeV2SettleBudget = previous })
}

func collapseRepeatedLines(s string) string {
	var out []string
	for _, line := range strings.SplitAfter(s, "\n") {
		if len(out) > 0 && out[len(out)-1] == line {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "")
}

// WORK-1318: OpenCode 2.x answers the first /api/model request for a location
// before its plugins and providers settle, with an empty list. Discovery must
// wait for the settled catalog instead of falling back to plain IDs, which
// carry no variants and made every saved thinking level "not advertised".
func TestDiscoverOpenCodeV2ModelsWaitsForCatalogToSettle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	dir := t.TempDir()
	t.Setenv("OPENCODE_TEST_STATE", filepath.Join(dir, "booted"))
	fake := filepath.Join(dir, "opencode")
	writeTestExecutable(t, fake, []byte(`#!/bin/sh
case "$1" in
 --version) echo 'opencode v2.4.5' ;;
 serve) echo 'server listening on http://127.0.0.1:1'; exec sleep 30 ;;
 api)
  [ "$4" = --server ] || { echo '{"data":[]}'; exit 0; }
  if [ ! -e "$OPENCODE_TEST_STATE" ]; then
   : > "$OPENCODE_TEST_STATE"
   echo '{"location":{"directory":"/w"},"data":[]}'
   exit 0
  fi
  echo '{"location":{"directory":"/w"},"data":[{"providerID":"local","id":"qwen","variants":[{"id":"off"},{"id":"low"},{"id":"high"}]}]}'
  ;;
 models) echo local/qwen ;;
 *) exit 1 ;;
esac
`))
	catalog, err := discoverOpenCodeModels(context.Background(), Command{Path: fake})
	models := catalog.Models
	if err != nil || len(models) != 1 || models[0].Thinking == nil {
		t.Fatalf("models = %+v, err = %v", models, err)
	}
	want := []ThinkingLevel{{Value: "off", Label: "Off"}, {Value: "low", Label: "Low"}, {Value: "high", Label: "High"}}
	if !reflect.DeepEqual(models[0].Thinking.SupportedLevels, want) {
		t.Fatalf("levels = %+v, want %+v", models[0].Thinking.SupportedLevels, want)
	}
	check, err := CheckThinkingLevelWith(func() (Catalog, error) {
		return Catalog{Models: models}, nil
	}, "opencode", "local/qwen", "off")
	if err != nil || !check.Valid {
		t.Fatalf("thinking level off rejected: %+v, %v", check, err)
	}
}

// WORK-1363: the first non-empty /api/model answer can hold the built-in
// models without the configured provider. Discovery must keep polling until
// the list stops changing instead of returning that partial list.
func TestDiscoverOpenCodeV2ModelsWaitsForProvidersToSettle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	previous := opencodeV2StableWindow
	opencodeV2StableWindow = 400 * time.Millisecond
	t.Cleanup(func() { opencodeV2StableWindow = previous })
	dir := t.TempDir()
	t.Setenv("OPENCODE_TEST_STATE", filepath.Join(dir, "polls"))
	fake := filepath.Join(dir, "opencode")
	writeTestExecutable(t, fake, []byte(`#!/bin/sh
case "$1" in
 --version) echo 'opencode v2.4.5' ;;
 serve) echo 'server listening on http://127.0.0.1:1'; exec sleep 30 ;;
 api)
  [ "$4" = --server ] || { echo '{"data":[]}'; exit 0; }
  echo x >> "$OPENCODE_TEST_STATE"
  if [ "$(wc -l < "$OPENCODE_TEST_STATE")" -lt 3 ]; then
   echo '{"location":{"directory":"/w"},"data":[{"providerID":"opencode","id":"big-pickle","variants":[]}]}'
   exit 0
  fi
  echo '{"location":{"directory":"/w"},"data":[{"providerID":"opencode","id":"big-pickle","variants":[]},{"providerID":"local","id":"qwen","variants":[{"id":"off"},{"id":"low"}]}]}'
  ;;
 models) echo opencode/big-pickle ;;
 *) exit 1 ;;
esac
`))
	catalog, err := discoverOpenCodeModels(context.Background(), Command{Path: fake})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range catalog.Models {
		if m.ID == "local/qwen" {
			found = m.Thinking != nil
		}
	}
	if !found {
		t.Fatalf("settled provider missing or without levels: %+v", catalog.Models)
	}
}

// WORK-1363: when OpenCode 2.x's catalog never settles inside the settle
// budget, the plain `opencode models` IDs carry no variants and must come back
// as an unverified fallback. Reported as verified, they rejected every saved
// thinking level as "does not advertise thinking-level control".
func TestDiscoverOpenCodeV2ModelsUnsettledCatalogIsFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	setOpenCodeV2SettleBudget(t, 400*time.Millisecond)
	dir := t.TempDir()
	fake := filepath.Join(dir, "opencode")
	writeTestExecutable(t, fake, []byte(`#!/bin/sh
case "$1" in
 --version) echo 'opencode v2.4.5' ;;
 serve) echo 'server listening on http://127.0.0.1:1'; exec sleep 30 ;;
 api) echo '{"data":[]}' ;;
 models) echo local/qwen ;;
 *) exit 1 ;;
esac
`))
	catalog, err := discoverOpenCodeModels(context.Background(), Command{Path: fake})
	if err != nil || len(catalog.Models) != 1 || !catalog.Fallback {
		t.Fatalf("catalog = %+v, err = %v; want one model with Fallback true", catalog, err)
	}
}
