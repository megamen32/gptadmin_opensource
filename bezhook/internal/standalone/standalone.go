// Package standalone runs expose_service on one computer without a Server. The
// command line and the MCP server are two callers of the same Engine, and the
// Engine leaves every decision about a link to the publisher package.
package standalone

import (
	"context"
	"crypto/rand"
	"errors"
	"maps"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/megamen32/gptadmin/bezhook/internal/links"
	"github.com/megamen32/gptadmin/bezhook/publisher"
)

const (
	owner  = "local"
	node   = "this-computer"
	target = "shell:" + node

	privateRefusal = "Nothing was published: this BezHook cannot ask visitors to sign in, so it has no private links. If the user agrees that anyone with the URL may open the service, repeat the call with private:false. Links with sign-in are made by expose_service in Bez Hands."
)

// Opener brings one link up and returns its hostname. The link must close when
// ctx ends; moved reports a new hostname if the transport later changes it.
type Opener func(ctx context.Context, g publisher.Grant, moved func(host string)) (host string, err error)

// Engine owns the links opened by this process.
type Engine struct {
	Catalog links.Dir
	Adapter string
	Domain  string
	Open    Opener
	// Destination and MaxTTL replace the publisher's limits for the command
	// line, whose fleet mode always allowed more than the tool does.
	Destination func(string) string
	MaxTTL      int64

	mu    sync.Mutex
	links map[string]*link
}

type link struct {
	grant  publisher.Grant
	ctx    context.Context
	cancel context.CancelFunc
	shared bool
}

func failure(message string, status int) (map[string]any, int) {
	return map[string]any{"error": message}, status
}

// Call performs one expose_service action. An HTTP status of 400 or more is a
// refusal, as in the Server.
func (e *Engine) Call(args map[string]any) (map[string]any, int) {
	args = maps.Clone(args)
	if args == nil {
		args = map[string]any{}
	}
	delete(args, "base_domain")
	if named, _ := args["target"].(string); !thisComputer(named) {
		return failure("target must be left out: a standalone BezHook publishes only this computer. Bez Hands publishes other machines.", http.StatusBadRequest)
	}
	args["target"] = node
	result, status := publisher.Dispatch(args, publisher.Adapters{
		Owner: owner, Now: time.Now(), BaseDomain: e.Domain, Scheme: "https",
		NewID:         func() string { return strings.ToLower(rand.Text())[:12] },
		CanonicalNode: func(string) string { return node },
		View:          func() (publisher.State, error) { return e.view(), nil },
		Update:        e.update,
		Authorize:     func(string, map[string]any) (map[string]any, int) { return nil, 0 },
		Available:     func(string) bool { return true },
		Audit:         func(string, map[string]any) {},
		Stop:          e.stop, Failure: failure,
		Adapter: func(string) string { return e.Adapter }, Open: e.open,
		PrivateRefusal: privateRefusal, Destination: e.Destination, MaxTTL: e.MaxTTL,
	})
	return present(result), status
}

func thisComputer(name string) bool {
	name = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(name)), "shell:")
	host, _ := os.Hostname()
	return name == "" || name == "local" || name == "localhost" || name == node || name == strings.ToLower(host)
}

// present removes what has no meaning without a Server.
func present(result map[string]any) map[string]any {
	receipts, _ := result["exposures"].([]map[string]any)
	if result["port"] != nil {
		receipts = append(receipts, result)
		result["next_step"] = "Anyone with the url can open it until it expires, is revoked, or this BezHook stops. The first request may need a few seconds."
	}
	for _, receipt := range receipts {
		delete(receipt, "target")
	}
	return result
}

// view joins this process's links with those of other processes.
func (e *Engine) view() publisher.State {
	grants := e.Catalog.List(time.Now())
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, l := range e.links {
		grants[id] = l.grant
	}
	return publisher.State{Grants: grants}
}

func (e *Engine) update(change func(*publisher.State) error) error {
	state := e.view()
	before := state.Grants
	if err := change(&state); err != nil {
		return err
	}
	for id, g := range state.Grants {
		if old, known := before[id]; !known || old != g {
			if err := e.store(g); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Engine) store(g publisher.Grant) error {
	if g.Revoked {
		e.Catalog.Remove(g.ID)
		e.stop(g.ID)
		return nil
	}
	e.mu.Lock()
	l := e.links[g.ID]
	e.mu.Unlock()
	if l != nil {
		return e.replace(l, g)
	}
	l = &link{grant: g, shared: e.Catalog.Put(g) == nil}
	l.ctx, l.cancel = context.WithDeadline(context.Background(), time.Unix(g.Expires, 0))
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.links == nil {
		e.links = map[string]*link{}
	}
	e.links[g.ID] = l
	go e.keep(g.ID, l.ctx)
	return nil
}

// replace changes a link that is already served. Another process withdraws a
// link by removing its catalog entry, so a missing entry ends the link here.
func (e *Engine) replace(l *link, g publisher.Grant) error {
	if l.shared && errors.Is(e.Catalog.Update(g), os.ErrNotExist) {
		e.stop(g.ID)
		return errors.New("it was revoked")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	l.grant = g
	return nil
}

// keep refreshes the catalog and closes the link once another process withdrew it.
func (e *Engine) keep(id string, ctx context.Context) {
	defer e.stop(id)
	tick := time.NewTicker(links.Beat)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			e.mu.Lock()
			l := e.links[id]
			e.mu.Unlock()
			if l == nil || l.shared && !e.Catalog.Touch(id, now) {
				return
			}
		}
	}
}

func (e *Engine) open(g publisher.Grant) (publisher.Grant, error) {
	ctx, ok := e.Context(g.ID)
	if !ok {
		return g, errors.New("it was closed while it was opening")
	}
	host, err := e.Open(ctx, g, func(host string) { e.Move(g.ID, host) })
	g.Address = host
	return g, err
}

// Move records that a transport assigned another hostname to a link.
func (e *Engine) Move(id, host string) {
	_ = e.update(func(st *publisher.State) error {
		*st = publisher.Placed(*st, publisher.Grant{ID: id, Address: host})
		return nil
	})
}

// Context ends when the link expires, is revoked or is withdrawn.
func (e *Engine) Context(id string) (context.Context, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if l := e.links[id]; l != nil {
		return l.ctx, true
	}
	return nil, false
}

func (e *Engine) stop(id string) {
	e.mu.Lock()
	l := e.links[id]
	delete(e.links, id)
	e.mu.Unlock()
	if l != nil {
		l.cancel()
		e.Catalog.Remove(id)
	}
}

// Close ends every link of this process.
func (e *Engine) Close() {
	e.mu.Lock()
	ids := make([]string, 0, len(e.links))
	for id := range e.links {
		ids = append(ids, id)
	}
	e.mu.Unlock()
	for _, id := range ids {
		e.stop(id)
	}
}
