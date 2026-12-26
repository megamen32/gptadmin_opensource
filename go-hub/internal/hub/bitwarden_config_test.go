package hub

import "testing"

// The setting is read from the environment with the other secret settings.
func TestBitwardenSettingIsReadFromEnvironment(t *testing.T) {
	t.Setenv("GPTADMIN_BITWARDEN_SECRET", "  ref-of-access-secret  ")
	if got := FromEnv().BitwardenSecretRef; got != "ref-of-access-secret" {
		t.Fatalf("BitwardenSecretRef = %q", got)
	}
	t.Setenv("GPTADMIN_BITWARDEN_SECRET", "")
	if got := FromEnv().BitwardenSecretRef; got != "" {
		t.Fatalf("empty setting gave %q", got)
	}
}
