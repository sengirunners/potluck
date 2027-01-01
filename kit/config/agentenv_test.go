package config

import "testing"

// What a daemon or a box must not inherit from the agent session that started it, and what it must keep.
func TestIsAgentEnv(t *testing.T) {
	for _, k := range []string{"CLAUDECODE", "CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_CHILD_SESSION",
		"CLAUDE_CODE_MESSAGING_TOKEN", "CLAUDE_CODE_CHILD_NOTES_DIR", "CLAUDE_CODE_STARTER_READS_FOLDER_SETTINGS",
		"CODEX_THREAD_ID", "CMUX_SOCKET_PATH"} {
		if !IsAgentEnv(k) {
			t.Errorf("%s describes one agent session and is not on the list", k)
		}
	}
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CLAUDE_CODE_USE_BEDROCK", "ANTHROPIC_API_KEY", "CODEX_HOME", "PATH"} {
		if IsAgentEnv(k) {
			t.Errorf("%s is a setting, not one session's, and would be dropped", k)
		}
	}
}
