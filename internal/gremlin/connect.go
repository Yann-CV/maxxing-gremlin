package gremlin

import (
	"errors"
	"fmt"
	"os"
	"os/exec"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

const setupGuide = `Guide me through configuring Gremlin, a CLI that runs coding tasks during calendar slots. Ask one question at a time and wait for my answers. Start by asking which calendar I use. Gremlin supports Google Calendar, Microsoft, CalDAV, and ICS.

Walk me through my calendar provider's prerequisites. Help me choose the default agent, a project folder, and a weekly or five-hour slot budget. Use the supported Gremlin CLI commands. For initial setup or entering calendar credentials, ask me to run gremlin init --manual in a separate terminal. I can use gremlin config set for individual non-secret settings. Keep passwords, client secrets, private calendar URLs, and login codes in the official sign-in pages or Gremlin's terminal prompts. Avoid reading config files or asking me to paste those values into this chat.

After configuration, have me run gremlin login to connect and verify the calendar, then gremlin slots and gremlin tick --dry-run to preview how my first slot would run. Ask before changing settings or enabling background polling.`

func interactiveTerminal() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

func connectCommand() *cobra.Command {
	var loginOnly, deviceAuth bool
	connect := command("connect AGENT", "Sign in to Codex or Claude Code and open guided setup", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		name := args[0]
		if !validAgent(name) {
			return errors.New("agent must be one of claude, codex")
		}
		if deviceAuth && name != "codex" {
			return errors.New("--device-auth is available for Codex")
		}
		if !loginOnly && !interactiveTerminal() {
			return errors.New("guided setup requires an interactive terminal. Use --login-only to sign in from this session")
		}
		c, err := loadConfig(false)
		if err != nil {
			return err
		}
		return connectAgent(cmd, c, name, loginOnly, deviceAuth)
	})
	connect.Flags().BoolVar(&loginOnly, "login-only", false, "Connect the account without starting guided setup")
	connect.Flags().BoolVar(&deviceAuth, "device-auth", false, "Use a device code for Codex sign-in")
	return connect
}

func connectAgent(cmd *cobra.Command, c config, name string, loginOnly, deviceAuth bool) error {
	argv, err := agentCommand(name, c.Agents[name].Command)
	if err != nil {
		return err
	}
	binary, err := exec.LookPath(argv[0])
	if err != nil {
		return fmt.Errorf("install %s or set agents.%s.command to its executable: %w", name, name, err)
	}
	ctx := cmd.Context()
	out := cmd.OutOrStdout()
	view := newTerminalView(out)
	if cmd.Name() != "init" {
		view.banner("Connect an agent", name)
	}
	newAgent := func(args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, binary, append(argv[1:], args...)...)
	}
	interactiveAgent := func(args ...string) error {
		child := newAgent(args...)
		child.Stdin, child.Stdout, child.Stderr = cmd.InOrStdin(), out, cmd.ErrOrStderr()
		return child.Run()
	}
	statusArgs, loginArgs := []string{"login", "status"}, []string{"login"}
	if name == "claude" {
		statusArgs, loginArgs = []string{"auth", "status"}, []string{"auth", "login"}
	}
	if deviceAuth {
		loginArgs = append(loginArgs, "--device-auth")
	}
	if err := newAgent(statusArgs...).Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		view.notice(noteMark, "Opening %s sign-in. Follow the prompts from its CLI.", name)
		if err := interactiveAgent(loginArgs...); err != nil {
			return fmt.Errorf("%s sign-in failed: %w", name, err)
		}
		if err := newAgent(statusArgs...).Run(); err != nil {
			return fmt.Errorf("could not verify %s sign-in: %w", name, err)
		}
	}
	view.notice(successMark, "Connected to %s.", name)
	if loginOnly {
		return nil
	}

	prompt := fmt.Sprintf("%s\n\nI connected %s for this setup. My current Gremlin default agent is %s and my calendar provider is %s.",
		setupGuide, name, c.Agent, fallback(c.Calendar.Provider, "unset"))
	view.notice(noteMark, "Opening guided Gremlin setup in %s.", name)
	if err := interactiveAgent(prompt); err != nil {
		return fmt.Errorf("%s guided setup ended with an error. Run gremlin init --manual for terminal setup: %w", name, err)
	}
	return nil
}
