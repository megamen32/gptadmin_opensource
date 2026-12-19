package hub

import "testing"

func TestNativeFileEffectMetadataIsDescriptive(t *testing.T) {
	tool := fileTransferToolDefinitionV3()
	effect := mapValue(mapValue(tool["_meta"])["io.gptadmin/effect"])
	if effect["class"] != "unknown" {
		t.Fatalf("multiplexed tool must default to unknown: %v", effect)
	}
	actions := mapValue(effect["actions"])
	if mapValue(actions["upload_commit"])["class"] != "transactional" || mapValue(actions["upload_chunk"])["class"] != "idempotent" || actions["upload_begin"] != nil {
		t.Fatalf("missing or optimistic trusted metadata: %v", actions)
	}
}
