package agenttasks

// Codex talks only to the Responses endpoint supplied by the guest image.
// No login or host-side provider configuration is needed for this mode.
var codex = Adapter{
	Name: "codex", About: "Codex (guest-local Responses provider)", Binary: "codex", Template: "agent",
	LocalProvider: "responses", ModelFlag: "--model",
	Argv: []string{"codex", "exec", "--ephemeral", "--ignore-user-config", "--ignore-rules", "--sandbox", "workspace-write",
		// exec has no one to approve anything; 0.180.0 no longer assumes so.
		"-c", `approval_policy="never"`,
		"-c", `model_provider="potluck"`,
		"-c", `model_providers.potluck={name="Potluck",base_url="http://127.0.0.1:11434/v1",wire_api="responses",requires_openai_auth=false}`,
		"-c", "analytics.enabled=false", "-c", "check_for_update_on_startup=false"},
}

// Keep the task's config and state out of the checkout, including on --keep.
// Start with an empty environment so inherited provider settings cannot redirect it.
const localEntry = `home=$(mktemp -d "$HOME"/potluck-codex.XXXXXXXX) || exit 125
mkdir -m 700 "$home/.codex" || exit 125
exec env -i HOME="$home" CODEX_HOME="$home/.codex" PATH="$PATH" "$@"
`
