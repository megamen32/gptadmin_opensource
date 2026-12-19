package hub

import "testing"

func TestOAuthReconnectSnapshotTreatsEmptyListsConsistently(t *testing.T) {
	profile, err := normalizeAccessProfile(AccessProfile{
		ID: "custom", Name: "Custom", InstructionSetID: "default",
		AccessMode: accessModeReadonly, ApprovalMode: "read_only", Version: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	stored := map[string]AccessProfile{"custom": profile}
	reviewed := cloneAccessProfiles(stored)
	client := oauthClientMetadata{ProfileID: "custom", ConsentProfileID: "custom", Role: "client", Onboarded: true}
	before := oauthReconnectBefore(client, reviewed)
	if after := oauthReconnectBefore(client, stored); after != before {
		t.Error("unchanged custom profile must have the same browser and token-commit fingerprint")
	}

	// Explicit filesystem deny-all and inherited policy are not equivalent,
	// nor is a different tool allowance or underlying consent revision.
	for _, field := range []string{"read", "write", "tool", "consent"} {
		t.Run(field, func(t *testing.T) {
			nextClient, nextProfile := client, profile
			empty := []string{}
			switch field {
			case "read":
				nextProfile.ReadRoots = &empty
			case "write":
				nextProfile.WriteRoots = &empty
			case "tool":
				nextProfile.AllowedTools = []string{"file_editor"}
			case "consent":
				nextClient.ConsentRevision = "new-consent"
			}
			if got := oauthReconnectBefore(nextClient, map[string]AccessProfile{"custom": nextProfile}); got == before {
				t.Fatal("material authorization change must invalidate the review")
			}
		})
	}
}
