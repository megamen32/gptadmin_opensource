package mcpclient

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

const managedStreamLimit = 8

// ListenResourceScoped does not consume an ordinary request slot; closing the
// scope cancels the subscription and waits for its partition to be released.
func (c *Client) ListenResourceScoped(ctx context.Context, agent supervisor.Agent, scope string, params map[string]any, emit func(int64, []byte) error) (err error) {
	if agent.Transport != "streamable-http" || agent.ProtocolAdapter != "" || emit == nil {
		return errors.New("managed child streaming requires streamable HTTP")
	}
	c.mu.Lock()
	if c.scopedStreamAdmission == nil {
		c.scopedStreamAdmission = make(chan struct{}, managedStreamLimit)
	}
	admission := c.scopedStreamAdmission
	c.mu.Unlock()
	select {
	case admission <- struct{}{}:
		defer func() { <-admission }()
	default:
		return errors.New("managed child stream capacity exhausted")
	}
	p, effective, err := c.acquireScope(agent, scope, ctx)
	if err != nil {
		return err
	}
	defer c.releaseScope(p)
	callCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(p.ctx, cancel)
	defer stop()
	defer cancel()
	if p.ctx.Err() != nil {
		return errors.New("mcp connection is closed")
	}
	session, secrets, err := p.client.getRemoteSession(effective)
	if err != nil {
		return err
	}
	defer func() { _, err = redactRemoteOutput(nil, err, secrets) }()
	s, ok := session.(*streamableSession)
	if !ok {
		return errors.New("managed child stream transport unavailable")
	}
	body, id, err := s.openResourceSubscription(callCtx, params)
	if err != nil {
		return err
	}
	defer body.Close()
	reader := newResourceEventReader(body)
	for {
		data, err := reader.next()
		if err != nil {
			return err
		}
		if callCtx.Err() != nil || p.ctx.Err() != nil || !p.client.definitionCurrent(effective) {
			return errors.New("mcp connection is closed")
		}
		var message map[string]any
		if json.Unmarshal(data, &message) != nil || message == nil {
			return errors.New("invalid managed child event")
		}
		if len(secrets) > 0 {
			message, _ = redactRemoteOutput(message, nil, secrets)
			data, err = json.Marshal(message)
			if err != nil {
				return err
			}
		}
		if err := emit(id, data); err != nil {
			return err
		}
	}
}
