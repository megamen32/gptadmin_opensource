package bezhook

import (
	"context"
	"sync"
)

// Events receives progress; the callbacks may run concurrently.
type Events struct {
	Gateway  func(GatewayState)
	Provider func(ProviderState)
	// Failed reports the end of one transport that did not stop on request.
	Failed func(provider string, err error)
}

// Run keeps every transport of the plan up until ctx ends. It returns the error
// of our own gateway, which alone decides the exit code of the command.
func Run(ctx context.Context, plan Plan, ev Events) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var gatewayErr error
	for _, name := range plan.Providers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			switch name {
			case "frp":
				if err = RunFanout(ctx, plan.Options, ev.Gateway); err != nil {
					gatewayErr = err
					if plan.NamedReader {
						cancel()
					}
				}
			case "cloudflared":
				err = RunCloudflared(ctx, plan.Options, ev.Provider)
			case "ngrok":
				err = RunNgrok(ctx, plan.Options, ev.Provider)
			}
			if err != nil {
				ev.Failed(name, err)
			}
		}()
	}
	wg.Wait()
	return gatewayErr
}
