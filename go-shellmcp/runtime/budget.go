package runtime

import "github.com/megamen32/gptadmin/go-shellmcp/internal/nodebudget"

// EnableNodeBudget runs only in the unified Node, before starting its executor.
func EnableNodeBudget() error { return nodebudget.Enable() }
