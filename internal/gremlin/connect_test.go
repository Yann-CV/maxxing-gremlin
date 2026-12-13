package gremlin

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestConnectAgent(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	wrapper := `"` + strings.ReplaceAll(executable, `\`, `\\`) + `" -test.run=^TestConnectFixture$ --`
	for _, tc := range []struct {
		name, agent, auth, want string
		loginOnly, deviceAuth   bool
	}{
		{"Codex guide", "codex", "signed-out", "login status\nlogin --device-auth\nlogin status\nguide\n", false, true},
		{"Claude login only", "claude", "signed-out", "auth status\nauth login\nauth status\n", true, false},
		{"Existing session", "claude", "signed-in", "auth status\nguide\n", false, false},
		{"Unverified login", "claude", "unverified", "auth status\nauth login\nauth status\n", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := filepath.Join(t.TempDir(), "args")
			t.Setenv("GREMLIN_TEST_CONNECT_TRACE", trace)
			t.Setenv("GREMLIN_TEST_CONNECT_AUTH", tc.auth)
			cmd := &cobra.Command{}
			cmd.SetContext(context.Background())
			cmd.SetOut(io.Discard)
			c := config{Agent: tc.agent, Agents: map[string]agentConfig{tc.agent: {Command: wrapper, Args: []string{"--unattended"}}}}
			if err := connectAgent(cmd, c, tc.agent, tc.loginOnly, tc.deviceAuth); (err != nil) != (tc.auth == "unverified") {
				t.Fatalf("unexpected connect error: %v", err)
			}
			calls, err := os.ReadFile(trace)
			if err != nil || string(calls) != tc.want {
				t.Fatalf("calls = %q, %v, want %q", calls, err, tc.want)
			}
		})
	}
}

func TestConnectFixture(t *testing.T) {
	trace := os.Getenv("GREMLIN_TEST_CONNECT_TRACE")
	if trace == "" {
		return
	}
	args := os.Args[3:]
	call := strings.Join(args, " ")
	if len(args) == 1 && strings.HasPrefix(args[0], "Guide me through configuring Gremlin") && strings.Contains(args[0], "gremlin init --manual") {
		call = "guide"
	}
	calls, _ := os.ReadFile(trace)
	if err := os.WriteFile(trace, append(calls, call+"\n"...), 0600); err != nil {
		os.Exit(2)
	}
	if call == "auth status" || call == "login status" {
		switch os.Getenv("GREMLIN_TEST_CONNECT_AUTH") {
		case "unverified":
			os.Exit(1)
		case "signed-out":
			if len(calls) == 0 {
				os.Exit(1)
			}
		}
	}
	os.Exit(0)
}
