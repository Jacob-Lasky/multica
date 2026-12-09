package agent

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net/url"
	"os"
	"reflect"
	"strings"
	"syscall"
	"time"
)

// OpenCode 2.x boots a location lazily and settles its plugins and providers
// after the first request for that directory has already been answered: its
// own API documents that the /api/model "snapshot may precede initial plugin
// settlement", and its ACP layer polls until the catalog is non-empty. A
// one-shot `opencode api --standalone` request therefore always receives an
// empty list, the discovery fell back to plain `opencode models` IDs, and
// every model lost its variants, so a saved thinking level was rejected as
// "does not advertise thinking-level control" (WORK-1318, OpenCode 2.4.5).
//
// opencodeV2SettleBudget bounds the wait for a non-empty list. OpenCode's ACP
// catalog load allows 5 s on an idle host; ten concurrent task starts took
// longer (WORK-1363), so the budget is 10 s. It leaves the rest of the
// discovery deadline for the `opencode models` fallback when the catalog is
// genuinely empty.
var (
	opencodeV2SettleBudget = 10 * time.Second
	opencodeV2PollInterval = 100 * time.Millisecond
	// opencodeV2StableWindow is how long the model list must stay identical
	// before it is trusted. Providers settle one at a time, so the first
	// non-empty answer can hold only the built-in models and miss the
	// configured one (WORK-1363: "model local/qwen4-35b-a3b was not found in
	// the runtime catalog" on 10 of 44 Qwen runs). DO NOT return the first
	// non-empty list again.
	opencodeV2StableWindow  = time.Second
	opencodeServeListenLine = "server listening on "
)

// discoverOpenCodeV2Models reads the 2.x model API, waiting for the catalog to
// settle. An explicitly selected server in the runtime prefix is asked
// directly. Otherwise discovery starts its own private `opencode serve`, so
// the profile environment and cwd are inherited and no resident service is
// started, and polls it until the catalog is populated.
func discoverOpenCodeV2Models(ctx context.Context, runtimeCmd Command, directory string) []Model {
	path := "/api/model?" + url.Values{"location[directory]": {directory}}.Encode()
	settleCtx, cancel := context.WithTimeout(ctx, opencodeV2SettleBudget)
	defer cancel()
	if server, _ := opencodeConnectionFromArgs(runtimeCmd.Prefix); server != "" {
		return pollOpenCodeV2Models(settleCtx, runtimeCmd, path, nil, nil)
	}
	// `--standalone` asks every client command for its own throwaway server;
	// discovery supplies one server for all its polls instead.
	private := runtimeCmd.withFilteredPrefix(func(prefix []string) []string {
		kept := make([]string, 0, len(prefix))
		for _, arg := range prefix {
			if arg != "--standalone" {
				kept = append(kept, arg)
			}
		}
		return kept
	})
	secret := make([]byte, 24)
	if _, err := rand.Read(secret); err != nil {
		return nil
	}
	env := append(os.Environ(), "OPENCODE_PASSWORD="+hex.EncodeToString(secret))

	serve := private.exec(settleCtx, "serve", "--hostname", "127.0.0.1", "--port", "0")
	hideAgentWindow(serve)
	serve.Env = env
	serve.WaitDelay = probeWaitDelay
	stdout, err := serve.StdoutPipe()
	if err != nil {
		return nil
	}
	if err := startOwnedProcessTree(serve, runtimeCmd.logger); err != nil {
		return nil
	}
	defer func() {
		signalProcessGroup(serve, syscall.SIGKILL)
		_ = serve.Wait()
		releaseProcessGroup(serve)
	}()

	serverURL := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(scanner.Text()), opencodeServeListenLine); ok {
				serverURL <- strings.TrimSpace(rest)
				break
			}
		}
		close(serverURL)
		// Keep draining so a chatty server never blocks on a full pipe.
		_, _ = io.Copy(io.Discard, stdout)
	}()
	var address string
	select {
	case address = <-serverURL:
	case <-settleCtx.Done():
	}
	if address == "" {
		return nil
	}
	return pollOpenCodeV2Models(settleCtx, private, path, []string{"--server", address}, env)
}

// pollOpenCodeV2Models repeats the model request until the list has been
// identical for opencodeV2StableWindow, or ctx ends. A request that fails or
// returns an empty list is retried: both are what a server whose location is
// still booting answers. A non-empty list is not final either, because
// providers settle incrementally; when ctx ends after one was seen, the last
// one is returned.
func pollOpenCodeV2Models(ctx context.Context, runtimeCmd Command, path string, connection, env []string) []Model {
	args := append([]string{"api", "GET", path}, connection...)
	var last []Model
	var stableSince time.Time
	for {
		cmd := runtimeCmd.exec(ctx, args...)
		hideAgentWindow(cmd)
		if env != nil {
			cmd.Env = env
		}
		if out, err := outputOwned(cmd, runtimeCmd.logger); err == nil {
			if models := parseOpenCodeV2Models(out); len(models) > 0 {
				if !reflect.DeepEqual(models, last) {
					last, stableSince = models, time.Now()
				} else if time.Since(stableSince) >= opencodeV2StableWindow {
					return last
				}
			}
		}
		select {
		case <-ctx.Done():
			return last
		case <-time.After(opencodeV2PollInterval):
		}
	}
}
