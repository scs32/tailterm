package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestReasoningLaunchArguments(t *testing.T) {
	command, err := reasoningCommand("printf '%s\\n'", "codex", "gpt-5.3-codex", "high", "codex")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("/bin/sh", "-c", command+" briefing").Output()
	if err != nil || string(out) != "-c\nmodel_reasoning_effort=\"high\"\nbriefing\n" {
		t.Fatalf("argv = %q, err = %v", out, err)
	}
	if unchanged, err := reasoningCommand("codex", "codex", "", "", "node unknown-wrapper.js"); err != nil || unchanged != "codex" {
		t.Fatalf("inherit changed: %q %v", unchanged, err)
	}
	claude, err := reasoningCommand("printf '%s\\n'", "claude", "claude-opus-5-5", "medium", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/bin/sh", "-c", claude+" briefing").Output(); err != nil || string(out) != "--effort\nmedium\nbriefing\n" {
		t.Fatalf("claude argv = %q, err = %v", out, err)
	}
	sonnet, err := reasoningCommand("printf '%s\\n'", "claude", "claude-sonnet-5-5", "high", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/bin/sh", "-c", sonnet+" briefing").Output(); err != nil || string(out) != "--effort\nhigh\nbriefing\n" {
		t.Fatalf("sonnet argv = %q, err = %v", out, err)
	}
	if _, err := reasoningCommand("claude", "claude", "claude-sonnet-5-5", "ultra", "claude"); err == nil || !strings.Contains(err.Error(), "unsupported claude") {
		t.Fatal("accepted claude-sonnet-5-5 ultra", err)
	}
	// wi_5688dd291b5f6455: both new IDs take max, as their provider pages list.
	astra, err := reasoningCommand("printf '%s\\n'", "codex", "gpt-6.3-astra", "max", "codex")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/bin/sh", "-c", astra+" briefing").Output(); err != nil || string(out) != "-c\nmodel_reasoning_effort=\"max\"\nbriefing\n" {
		t.Fatalf("gpt-6.3-astra argv = %q, err = %v", out, err)
	}
	if _, err := reasoningCommand("codex", "codex", "gpt-6.3-astra", "minimal", "codex"); err == nil || !strings.Contains(err.Error(), "unsupported codex") {
		t.Fatal("accepted gpt-6.3-astra minimal", err)
	}
	opus, err := reasoningCommand("printf '%s\\n'", "claude", "claude-opus-5-6", "max", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/bin/sh", "-c", opus+" briefing").Output(); err != nil || string(out) != "--effort\nmax\nbriefing\n" {
		t.Fatalf("claude-opus-5-6 argv = %q, err = %v", out, err)
	}
	if _, err := reasoningCommand("claude", "claude", "claude-opus-5-6", "ultra", "claude"); err == nil || !strings.Contains(err.Error(), "unsupported claude") {
		t.Fatal("accepted claude-opus-5-6 ultra", err)
	}
	if _, err := reasoningCommand("claude --effort high", "claude", "claude-opus-5-5", "low", "claude"); err == nil || !strings.Contains(err.Error(), "remove --effort") {
		t.Fatal("accepted conflicting claude effort", err)
	}
	if _, err := reasoningCommand("codex", "codex", "gpt-6-sol", "medium", "codex"); err != nil {
		t.Fatal("rejected gpt-6-sol medium", err)
	}
	for _, effort := range []string{"low", "medium", "high", "xhigh"} {
		if _, err := reasoningCommand("codex", "codex", "gpt-6.1-sol", effort, "codex"); err != nil {
			t.Fatal("rejected gpt-6.1-sol", effort, err)
		}
	}
	for _, tc := range []struct{ runtime, model, effort string }{
		{"claude", "", "high"}, {"claude", "opus", "high"}, {"claude", "claude-haiku-4-5", "low"}, {"claude", "claude-opus-5-5", "ultra"}, {"gemini", "gemini-2.5-pro", "high"}, {"codex", "", "high"}, {"codex", "custom/model", "high"}, {"codex", "gpt-5.3-codex", "max"}, {"codex", "gpt-6.1-sol", "max"}, {"codex", "gpt-5.3-codex", "$(id)"},
	} {
		if _, err := reasoningCommand("codex", tc.runtime, tc.model, tc.effort, "codex"); err == nil {
			t.Fatalf("accepted %#v", tc)
		}
	}
	if _, err := reasoningCommand("codex -c model_reasoning_effort=high", "codex", "gpt-5.3-codex", "low", "codex"); err == nil || !strings.Contains(err.Error(), "remove") {
		t.Fatal("accepted conflicting reasoning", err)
	}
	if _, err := reasoningCommand("node unknown-wrapper.js", "codex", "gpt-5.6-sol", "high", "node unknown-wrapper.js"); err == nil || !strings.Contains(err.Error(), "native codex") {
		t.Fatal("accepted custom wrapper reasoning", err)
	}
}
