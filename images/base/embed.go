// Package base holds the build context of the standard agent image.
package base

import "embed"

//go:embed Dockerfile agent-start agent-run agent-setup agent-session-hook agent-activity-hook agent-msg claude-settings.json codex-requirements.toml codex.rules agy-hooks.json tmux.conf
var Files embed.FS
