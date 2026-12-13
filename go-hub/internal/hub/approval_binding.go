package hub

import "time"

func approvalMatches(a approvalRequest, profile, actor, target, tool, digest string, now time.Time) bool {
	return a.Status == "approved" && now.Before(a.ExpiresAt) && a.ProfileID == profile && a.Actor == actor && a.Target == target && a.Tool == tool && a.ArgumentsDigest == digest
}
