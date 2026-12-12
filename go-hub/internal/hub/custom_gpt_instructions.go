package hub

import _ "embed"

// Bundled with the executable for Node installations that do not ship the
// legacy public directory document. The build checks equality with the source.
//
//go:embed custom_gpt_instructions.md
var embeddedCustomGPTInstructions string
