// One release, one pinned pair. No command, path or executable comes from the network.
package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	mesh "github.com/megamen32/mesh-core/bindings/go"
)

type observation struct {
	ID, Writer, Role, Revision, Roster string
	Fresh, Writable, Idle, Held        bool
}

func admit(a, b observation, writer, reader, revision, stable string) bool {
	return writer != "" && reader != "" && writer != reader && revision != "" && stable != "" &&
		a.ID == writer && b.ID == reader && a.Writer == writer && b.Writer == writer &&
		a.Role == "writer" && a.Writable && b.Role == "reader" && !b.Writable &&
		a.Revision == revision && b.Revision == stable && a.Roster != "" && a.Roster == b.Roster &&
		a.Fresh && b.Fresh && a.Idle && b.Idle && !a.Held && !b.Held
}

type request struct {
	Session, Phase, Candidate string
	Step                      int
	Target                    observation
}

type receipt struct {
	Session, Phase            string
	Step                      int
	ProjectFence, TargetFence uint64
}

type check struct {
	Reader                    observation
	ProjectFence, TargetFence uint64
}

var denied = errors.New("native release admission refused")

func serve(args []string) error {
	socket, writer, reader, old, candidate, stable, session := args[0], args[1], args[2], args[3], args[4], args[5], args[6]
	if candidate == "" || old == candidate || len(session) < 32 {
		return denied
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return err
	}
	defer l.Close()
	if err = os.Chmod(socket, 0600); err != nil {
		return err
	}
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	if err = out.Encode("ready"); err != nil {
		return err
	}
	var first check
	for step := 1; ; step++ {
		if err = l.SetDeadline(time.Now().Add(90 * time.Second)); err != nil {
			return err
		}
		conn, err := l.AcceptUnix()
		if err != nil {
			return err
		}
		var msg struct {
			Peer string
			Body request
		}
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		raw, err := io.ReadAll(io.LimitReader(conn, 16385))
		if err != nil || len(raw) > 16384 || json.Unmarshal(raw, &msg) != nil {
			return denied
		}
		q := msg.Body
		if msg.Peer != writer || q.Session != session || q.Candidate != candidate || q.Step != step || (step == 1) != (q.Phase == "begin") {
			return denied
		}
		if err = out.Encode(q.Phase); err != nil {
			return err
		}
		var c check
		if err = in.Decode(&c); err != nil {
			return err
		}
		if step == 1 {
			first = c
		}
		if c != first || c.ProjectFence == 0 || c.TargetFence == 0 {
			return denied
		}
		revision := old
		switch q.Phase {
		case "commit":
			revision = candidate
		case "begin", "rollback":
		case "check":
			// The independent observer still sees the signed coordinator while its Hub drains.
			if q.Target.Roster != first.Reader.Roster || q.Target.ID != writer || q.Target.Writer != writer || !q.Target.Fresh || q.Target.Held || !q.Target.Idle {
				return denied
			}
		default:
			return denied
		}
		if q.Phase != "check" && !admit(q.Target, c.Reader, writer, reader, revision, stable) {
			return denied
		}
		err = json.NewEncoder(conn).Encode(receipt{session, q.Phase, step, c.ProjectFence, c.TargetFence})
		conn.Close()
		if err != nil {
			return err
		}
		if q.Phase == "commit" || q.Phase == "rollback" {
			return nil
		}
	}
}

func observerMatches(local, writer, reader, expected string) bool {
	return local != "" && local == expected && writer != reader && (local == writer || local == reader)
}

func run(args []string) error {
	if len(args) == 5 && args[0] == "observe" {
		c, err := mesh.New(args[1])
		if err != nil {
			return err
		}
		status, err := c.Status(context.Background())
		if err != nil {
			return err
		}
		var roles map[string]struct {
			Owner string `json:"owner_node_id"`
		}
		var alive map[string]json.RawMessage
		var local string
		if json.Unmarshal(status["owners"], &roles) != nil || json.Unmarshal(status["alive_table"], &alive) != nil ||
			roles["coordinator"].Owner != args[2] || len(alive) != 2 || alive[args[2]] == nil || alive[args[3]] == nil ||
			json.Unmarshal(status["node_id"], &local) != nil || !observerMatches(local, args[2], args[3], args[4]) {
			return denied
		}
		return nil
	}
	if len(args) == 8 && args[0] == "serve" {
		return serve(args[1:])
	}
	if len(args) != 3 || args[0] != "send" {
		return denied
	}
	c, err := mesh.New(args[1])
	if err != nil {
		return err
	}
	var q request
	if err = json.NewDecoder(os.Stdin).Decode(&q); err != nil {
		return err
	}
	raw, err := c.Send(context.Background(), mesh.SendRequest{Peer: args[2], Service: "gptadmin-update", TaskID: rand.Text(), Body: q})
	if err != nil {
		return err
	}
	var r receipt
	if json.Unmarshal(raw, &r) != nil || r.Session != q.Session || r.Step != q.Step || r.Phase != q.Phase || r.ProjectFence == 0 || r.TargetFence == 0 {
		return denied
	}
	return json.NewEncoder(os.Stdout).Encode(r)
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
