package standalone

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/megamen32/gptadmin/bezhook/internal/bezhook"
	"github.com/megamen32/gptadmin/bezhook/publisher"
)

const openLimit = 45 * time.Second

// Plans resolves the settings for one link.
type Plans func(g publisher.Grant) (bezhook.Plan, error)

// OpenPlan returns an Opener that waits until the link's first transport works,
// so a caller never receives a URL that was only hoped for. running lets the
// process wait until closed transports have released their names.
func OpenPlan(plans Plans, running *sync.WaitGroup) Opener {
	return func(ctx context.Context, g publisher.Grant, moved func(string)) (string, error) {
		plan, err := plans(g)
		if errors.Is(err, bezhook.ErrNoProvider) {
			return "", errors.New(strings.Join(plan.Notes, "; "))
		}
		if err != nil {
			return "", err
		}
		run := &opening{ready: make(chan string, 1), failed: make(chan error, 1), moved: moved}
		running.Add(1)
		go func() {
			defer running.Done()
			_ = bezhook.Run(ctx, plan, bezhook.Events{
				Gateway: func(st bezhook.GatewayState) { run.gateway(plan.URL, st) },
				Provider: func(st bezhook.ProviderState) {
					if st.Online {
						run.online(st.URL)
					} else if run.trouble(st.Name + ": " + st.Err); st.Exited {
						run.fail(errors.New(st.Name + ": " + st.Err))
					}
				},
				Failed: func(name string, err error) { run.fail(explain(name, err)) },
			})
		}()
		limit := time.NewTimer(openLimit)
		defer limit.Stop()
		select {
		case host := <-run.ready:
			return host, nil
		case err := <-run.failed:
			return "", err
		case <-ctx.Done():
			return "", errors.New("it ended before it was ready")
		case <-limit.C:
			return "", errors.New("no answer from the " + plan.Providers[0] + " transport" + run.reason() + ". Another one can be set in ~/.bezhook.toml: backend = \"cloudflared\" or \"ngrok\"")
		}
	}
}

func explain(name string, err error) error {
	if err.Error() == "reader name rejected" {
		return errors.New("the name is taken or not permitted; choose another name or leave it out")
	}
	return errors.New(name + ": " + err.Error())
}

// opening turns transport events into one first address and later moves.
type opening struct {
	mu     sync.Mutex
	host   string
	last   string
	ready  chan string
	failed chan error
	moved  func(string)
}

func (o *opening) gateway(url string, st bezhook.GatewayState) {
	if st.Online {
		o.online(url)
	} else if st.Err != "" {
		o.trouble(st.Err)
	}
}

func (o *opening) online(url string) {
	host := bezhook.Hostname(url)
	o.mu.Lock()
	before := o.host
	o.host = host
	o.mu.Unlock()
	switch {
	case before == "":
		o.ready <- host
	case before != host:
		o.moved(host)
	}
}

func (o *opening) trouble(text string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.last = text
}

func (o *opening) fail(err error) {
	select {
	case o.failed <- err:
	default:
	}
}

func (o *opening) reason() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.last == "" {
		return ""
	}
	return " (" + o.last + ")"
}
