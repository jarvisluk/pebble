package config

import (
	_ "embed"
	"os"
	"path/filepath"
	"strings"
)

const (
	PebbleSetupSkillName  = "pebble-setup"
	PebbleRippleSkillName = "pebble-ripple"
)

//go:embed skills/pebble-setup/SKILL.md
var pebbleSetupSkillMD string

//go:embed skills/pebble-ripple/SKILL.md
var pebbleRippleSkillMD string

// PebbleSetupSkillText returns the managed SKILL.md content describing Pebble's
// interfaces, model switching, global settings, and safety guardrails.
func PebbleSetupSkillText() string {
	return pebbleSetupSkillMD
}

// PebbleRippleSkillText returns the managed SKILL.md content describing Pebble's
// Ripple multi-subsession orchestration protocol.
func PebbleRippleSkillText() string {
	return pebbleRippleSkillMD
}

func writeSkillFileIfChanged(target, content string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	if cur, err := os.ReadFile(target); err == nil && string(cur) == content {
		return nil
	}
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// EnsureClaudeWorkspaceSkill writes .claude/skills/pebble-setup/SKILL.md into
// workspace so Claude Code discovers the skill locally inside the bot workspace.
func EnsureClaudeWorkspaceSkill(workspace string) error {
	ws := strings.TrimSpace(workspace)
	if ws == "" {
		return nil
	}
	if err := writeSkillFileIfChanged(filepath.Join(ws, ".claude", "skills", PebbleSetupSkillName, "SKILL.md"), PebbleSetupSkillText()); err != nil {
		return err
	}
	return writeSkillFileIfChanged(filepath.Join(ws, ".claude", "skills", PebbleRippleSkillName, "SKILL.md"), PebbleRippleSkillText())
}

// EnsureWorkspaceSkill writes the managed pebble-setup and pebble-ripple skills into the bot's
// cross-tool .agents/skills directory (and .claude/skills when running Claude Code).
func EnsureWorkspaceSkill(bot *BotConfig) error {
	if bot == nil || strings.TrimSpace(bot.Workspace) == "" {
		return nil
	}
	if err := writeSkillFileIfChanged(filepath.Join(bot.Workspace, ".agents", "skills", PebbleSetupSkillName, "SKILL.md"), PebbleSetupSkillText()); err != nil {
		return err
	}
	if err := writeSkillFileIfChanged(filepath.Join(bot.Workspace, ".agents", "skills", PebbleRippleSkillName, "SKILL.md"), PebbleRippleSkillText()); err != nil {
		return err
	}
	if bot.Harness == "claude" {
		if err := EnsureClaudeWorkspaceSkill(bot.Workspace); err != nil {
			return err
		}
	}
	return nil
}
