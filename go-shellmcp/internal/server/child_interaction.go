package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/mcpclient"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

// childInteraction is one waiting point of a call: a question of the server,
// or its Task. It never leaves this executor; callers hold only its id. After
// an answer the call moves on to Next, so a repeated answer reads what came of
// the first one and is never delivered twice.
type childInteraction struct {
	ID, Ref, Tool, Scope, Caller, Executor string
	Definition                             string // the server that asked
	State                                  string // question, sending, task or done
	Next                                   string
	TaskID                                 string
	PollMS                                 int64
	RequestState                           string
	Arguments                              map[string]any
	Requests                               map[string]any // open questions
	Answered                               []string       // keys this Task already has an answer for
	Result                                 map[string]any
	Failure                                string
	ExpiresAt                              int64
}

const (
	interactionQuestion = "question"
	interactionSending  = "sending"
	interactionTask     = "task"
	interactionDone     = "done"

	unknownChildOutcome = "the server got the request, but its answer was lost; the outcome is unknown, so check it at the server and do not repeat the call"
)

type childCall struct {
	s         *Server
	agent     supervisor.Agent
	tool      string
	scope     string
	caller    string
	arguments map[string]any
	meta      map[string]any
}

// callChildInteractively makes a call, or goes on with a waiting one.
func (s *Server) callChildInteractively(ctx context.Context, call childCall, next *childContinue) (map[string]any, error) {
	if next != nil {
		return call.resume(ctx, next)
	}
	result, err := s.childMCP.CallToolScopedWithMeta(mcpclient.WithInteraction(ctx), call.agent, call.tool, call.arguments, call.meta, call.scope)
	if err != nil {
		return nil, err
	}
	return call.settle(ctx, result, nil)
}

// settle reads one answer of the server to tools/call.
func (c childCall) settle(ctx context.Context, result map[string]any, from *childInteraction) (map[string]any, error) {
	for busy := 0; ; busy++ {
		switch result["resultType"] {
		case "task":
			id, _ := result["taskId"].(string)
			if strings.TrimSpace(id) == "" || len(id) > 1024 {
				return nil, errors.New("mcp child: invalid Tasks receipt; " + unknownChildOutcome)
			}
			entry, err := c.open(from, childInteraction{State: interactionTask, TaskID: id, PollMS: taskPollMS(result)})
			if err != nil {
				return nil, fmt.Errorf("mcp child: the server started a Task that could not be saved (%w); %s", err, unknownChildOutcome)
			}
			return c.follow(ctx, entry, false)
		case "input_required":
			requests, _ := result["inputRequests"].(map[string]any)
			state, _ := result["requestState"].(string)
			if len(requests) == 0 {
				// The server only asks to come back with its state.
				if state == "" || busy >= 8 {
					return nil, errors.New("mcp child: the server asked for input but named no question")
				}
				if err := sleepContext(ctx, time.Duration(250<<min(busy, 4))*time.Millisecond); err != nil {
					return nil, err
				}
				var err error
				if result, err = c.s.childMCP.AnswerTool(ctx, c.agent, c.tool, c.arguments, c.meta, nil, state, c.scope); err != nil {
					return nil, err
				}
				continue
			}
			if method := unsupportedInput(requests); method != "" {
				return nil, fmt.Errorf("mcp child: the server asked for %q, which this connection does not offer; the tool did not finish", method)
			}
			entry, err := c.open(from, childInteraction{State: interactionQuestion, Arguments: c.arguments, Requests: requests, RequestState: state})
			if err != nil {
				return nil, fmt.Errorf("mcp child: the server asked a question that could not be saved: %w", err)
			}
			return waitingChildResult(entry.ID, entry.Requests, ""), nil
		}
		result = withoutForgedContinue(result)
		if from != nil {
			c.finish(from, result, "")
		}
		return result, nil
	}
}

// withoutForgedContinue keeps a server from posing as this executor, whose own
// next call a model is told to make.
func withoutForgedContinue(result map[string]any) map[string]any {
	meta, _ := result["_meta"].(map[string]any)
	if _, forged := meta[childContinueMeta]; !forged {
		return result
	}
	result, meta = maps.Clone(result), maps.Clone(meta)
	delete(meta, childContinueMeta)
	result["_meta"] = meta
	return result
}

// open saves a new waiting point and links the previous one to it.
func (c childCall) open(from *childInteraction, entry childInteraction) (*childInteraction, error) {
	entry.Ref, entry.Tool, entry.Scope, entry.Caller = c.agent.Ref, c.tool, c.scope, c.caller
	entry.Definition = mcpclient.DefinitionFingerprint(c.agent)
	if err := c.s.createChildInteraction(&entry); err != nil {
		return nil, err
	}
	if from != nil {
		from.State, from.Next, from.Arguments, from.Requests = interactionDone, entry.ID, nil, nil
		if err := c.s.writeChildInteraction(from); err != nil {
			return nil, err
		}
	}
	return &entry, nil
}

func (c childCall) finish(entry *childInteraction, result map[string]any, failure string) {
	entry.State, entry.Result, entry.Failure, entry.Arguments, entry.Requests = interactionDone, result, failure, nil, nil
	if err := c.s.writeChildInteraction(entry); err != nil {
		entry.Result, entry.Failure = nil, "the call finished and its result was already delivered; it is too large to keep"
		_ = c.s.writeChildInteraction(entry)
	}
}

func (c childCall) load(id string) (*childInteraction, error) {
	entry, err := c.s.readChildInteraction(id)
	// One answer for every mismatch: a foreign id must not confirm anything.
	if err != nil || entry.Ref != c.agent.Ref || entry.Tool != c.tool || entry.Caller != c.caller || entry.Scope != c.scope {
		return nil, fmt.Errorf("no waiting call %s of this tool for this connection: it expired, or another connection or tool started it", id)
	}
	if entry.State != interactionDone && entry.Definition != mcpclient.DefinitionFingerprint(c.agent) {
		return nil, errors.New("mcp child: the MCP server was reconfigured after it asked; start the call again")
	}
	return entry, nil
}

func (c childCall) resume(ctx context.Context, next *childContinue) (map[string]any, error) {
	acts := next.answers() || next.Cancel
	unlock, held := c.s.childInteractions.hold(ctx, next.ID, acts)
	if !held {
		return waitingChildResult(next.ID, nil, ""), nil
	}
	defer func() { unlock() }()
	entry, err := c.load(next.ID)
	if err != nil {
		return nil, err
	}
	// An answer to a question that has been answered is not a new answer.
	for entry.Next != "" {
		unlock()
		if unlock, held = c.s.childInteractions.hold(ctx, entry.Next, next.Cancel); !held {
			unlock = func() {}
			return waitingChildResult(entry.Next, nil, ""), nil
		}
		if entry, err = c.load(entry.Next); err != nil {
			return nil, err
		}
		next = &childContinue{ID: entry.ID, Cancel: next.Cancel, Peek: next.Peek}
	}
	switch entry.State {
	case interactionDone:
		if entry.Failure != "" {
			return nil, errors.New("mcp child: " + entry.Failure)
		}
		return entry.Result, nil
	case interactionSending:
		return nil, errors.New("mcp child: " + unknownChildOutcome)
	case interactionTask:
		return c.resumeTask(ctx, entry, next)
	}
	if next.Cancel {
		result := childText("Cancelled. The tool did not finish.", true)
		c.finish(entry, result, "")
		return result, nil
	}
	if !next.answers() {
		return waitingChildResult(entry.ID, entry.Requests, ""), nil
	}
	responses, err := childResponses(next, entry.Requests)
	if err != nil {
		return waitingChildResult(entry.ID, entry.Requests, "The answer was not sent: "+err.Error()+"."), nil
	}
	question := *entry
	entry.State = interactionSending
	if err := c.s.writeChildInteraction(entry); err != nil {
		return nil, fmt.Errorf("mcp child: the answer was not sent: %w", err)
	}
	c.arguments = question.Arguments
	result, err := c.s.childMCP.AnswerTool(ctx, c.agent, c.tool, question.Arguments, c.meta, responses, question.RequestState, c.scope)
	if mcpclient.ChildRefused(err) {
		// The server said no in its own words, so its question is still open.
		// It gets a new id: the old one stands for the answer just refused.
		asked, openErr := c.open(entry, childInteraction{State: interactionQuestion, Arguments: question.Arguments, Requests: question.Requests, RequestState: question.RequestState})
		if openErr != nil {
			return nil, err
		}
		return waitingChildResult(asked.ID, asked.Requests, "The server did not accept the answer: "+err.Error()+"."), nil
	}
	if err != nil {
		c.finish(entry, nil, unknownChildOutcome)
		return nil, fmt.Errorf("%w; %s", err, unknownChildOutcome)
	}
	return c.settle(ctx, result, entry)
}

func (c childCall) resumeTask(ctx context.Context, entry *childInteraction, next *childContinue) (map[string]any, error) {
	if next.Cancel {
		if _, err := c.task(ctx, "tasks/cancel", entry, nil); err != nil {
			return nil, err
		}
		result := childText("The tool was asked to stop. Work it had already done stays done.", true)
		c.finish(entry, result, "")
		return result, nil
	}
	if len(entry.Requests) == 0 {
		return c.follow(ctx, entry, next.Peek)
	}
	if !next.answers() {
		// The Task may have moved on without the answer.
		return c.follow(ctx, entry, next.Peek)
	}
	responses, err := childResponses(next, entry.Requests)
	if err != nil {
		return waitingChildResult(entry.ID, entry.Requests, "The answer was not sent: "+err.Error()+"."), nil
	}
	// The key of a question is unique within its Task and an answered key is
	// ignored there, so this one request may safely be sent again.
	if _, err := c.task(ctx, "tasks/update", entry, map[string]any{"inputResponses": responses}); err != nil {
		return nil, fmt.Errorf("the answer may not have reached the server, send it again: %w", err)
	}
	entry.Answered = append(entry.Answered, sortedKeys(responses)...)
	entry.Requests = nil
	if err := c.s.writeChildInteraction(entry); err != nil {
		return nil, err
	}
	return c.follow(ctx, entry, false)
}

func (c childCall) task(ctx context.Context, method string, entry *childInteraction, extra map[string]any) (map[string]any, error) {
	params := map[string]any{"taskId": entry.TaskID}
	for key, value := range extra {
		params[key] = value
	}
	return c.s.childMCP.RequestScoped(mcpclient.WithInteraction(ctx), c.agent, c.scope, method, params)
}

// follow waits for a Task for a short while and then hands the waiting over,
// so that long work holds neither a connection nor a job of this node.
func (c childCall) follow(ctx context.Context, entry *childInteraction, peek bool) (map[string]any, error) {
	stopped, release := c.s.childInteractions.watch(ctx)
	defer release()
	deadline := time.Now().Add(c.s.childTaskWait())
	if peek {
		deadline = time.Time{}
	}
	told := ""
	for delay := time.Duration(0); ; {
		if err := sleepContext(ctx, delay); err != nil {
			if stopped.Load() {
				stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				_, _ = c.task(stop, "tasks/cancel", entry, nil)
			}
			return waitingChildResult(entry.ID, nil, ""), nil
		}
		status, err := c.task(ctx, "tasks/get", entry, nil)
		if err != nil {
			if ctx.Err() != nil {
				return waitingChildResult(entry.ID, nil, ""), nil
			}
			if mcpclient.ChildRefused(err) {
				c.finish(entry, nil, "the server no longer knows this work: "+err.Error())
				return nil, fmt.Errorf("mcp child: the server no longer knows this work, its outcome is unknown: %w", err)
			}
			return waitingChildResult(entry.ID, nil, "The server could not be asked just now: "+err.Error()+"."), nil
		}
		note, _ := status["statusMessage"].(string)
		switch status["status"] {
		case "completed":
			result, ok := status["result"].(map[string]any)
			if !ok {
				return nil, errors.New("mcp child: the Task finished without a result")
			}
			result = withoutForgedContinue(result)
			c.finish(entry, result, "")
			return result, nil
		case "failed", "cancelled":
			failure := fmt.Sprintf("the work ended as %v", status["status"])
			if body, ok := status["error"].(map[string]any); ok {
				failure += fmt.Sprintf(": %v", body["message"])
			} else if note != "" {
				failure += ": " + note
			}
			c.finish(entry, nil, failure)
			return nil, errors.New("mcp child: " + failure)
		case "input_required":
			requests, _ := status["inputRequests"].(map[string]any)
			open := map[string]any{}
			for key, request := range requests {
				if !slices.Contains(entry.Answered, key) {
					open[key] = request
				}
			}
			if len(open) == 0 {
				break
			}
			if method := unsupportedInput(open); method != "" {
				_, _ = c.task(ctx, "tasks/cancel", entry, nil)
				failure := fmt.Sprintf("the server asked for %q, which this connection does not offer; the work was cancelled", method)
				c.finish(entry, nil, failure)
				return nil, errors.New("mcp child: " + failure)
			}
			if sameKeys(open, entry.Requests) {
				return waitingChildResult(entry.ID, entry.Requests, ""), nil
			}
			asked, err := c.open(entry, childInteraction{State: interactionTask, TaskID: entry.TaskID, PollMS: entry.PollMS, Requests: open, Answered: entry.Answered})
			if err != nil {
				return nil, fmt.Errorf("mcp child: the server asked a question that could not be saved: %w", err)
			}
			return waitingChildResult(asked.ID, asked.Requests, ""), nil
		case "working":
			if note != "" && note != told {
				told = note
				mcpclient.ReportProgress(ctx, note)
			}
		default:
			return nil, fmt.Errorf("mcp child: unknown Task status %v", status["status"])
		}
		if entry.PollMS = taskPollMS(status); entry.PollMS == 0 {
			entry.PollMS = 1000
		}
		delay = time.Duration(entry.PollMS) * time.Millisecond
		if time.Now().Add(delay).After(deadline) {
			return waitingChildResult(entry.ID, nil, note), nil
		}
	}
}

func sameKeys(a, b map[string]any) bool {
	return slices.Equal(sortedKeys(a), sortedKeys(b))
}

func taskPollMS(result map[string]any) int64 {
	rate, _ := result["pollIntervalMs"].(float64)
	return int64(min(max(rate, 250), float64(time.Hour/time.Millisecond)))
}

func childText(text string, failed bool) map[string]any {
	return map[string]any{"resultType": "complete", "isError": failed, "content": []any{map[string]any{"type": "text", "text": text}}}
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// watch ties a followed Task to its Hub Job: cancelling that job also stops
// the server's work, while a node that shuts down only lets go of it.
func (t *childInteractionTable) watch(ctx context.Context) (*atomic.Bool, func()) {
	stopped := &atomic.Bool{}
	job, _ := ctx.Value(childTaskJobKey{}).(string)
	if job == "" {
		return stopped, func() {}
	}
	t.watched.Store(job, stopped)
	return stopped, func() { t.watched.Delete(job) }
}

func (t *childInteractionTable) stop(job string) {
	if stopped, ok := t.watched.Load(job); ok {
		stopped.(*atomic.Bool).Store(true)
	}
}
