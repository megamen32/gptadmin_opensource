//go:build linux || darwin

package server

import (
	"bufio"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
)

// masksLocally reports whether this process, not a remote Hub, masks the output.
func (s *Server) masksLocally(req shell.Request) bool {
	return s.cfg.OutputFilter != nil && !req.WithholdOutput && len(req.OutputKey) == 0
}

func (s *Server) localOutputStart(job string) ([]byte, error) {
	if s.cfg.OutputSecrets == nil {
		_, _, err := s.cfg.OutputFilter(job)
		return nil, err
	}
	return s.cfg.OutputSecrets(job)
}

// openLocalOutput gives a finished command the receipt it would have had
// without the separate process: masked, with the tail and the whole long stream
// in the ordinary spill directory. Repeating it writes the same files.
func (s *Server) openLocalOutput(root *os.Root, a cipher.AEAD, id workerRunIdentity, out hub.TaskResult, local workerLocalOutput) hub.TaskResult {
	withheld := func() hub.TaskResult {
		out.Result, out.Error = nil, map[string]any{"code": "receipt_redaction_unavailable", "message": "output withheld"}
		return out
	}
	p, err := s.openDetachedWorkerIntent(root, a, id)
	if err != nil || s.cfg.OutputFilter == nil {
		return withheld()
	}
	chunk, value, err := s.cfg.OutputFilter(id.Job, p.StartMask)
	if err != nil {
		return withheld()
	}
	local.Result.ProtectedStreams = local.Streams
	res, err := shell.FinishSealed(local.Result, s.cfg.LogLimit, s.cfg.SpillDir, chunk, func(stream string) (io.ReadCloser, error) {
		return openWorkerSpool(root, a, id, stream)
	})
	if err != nil {
		// The command is done; only its output could not be kept.
		out.Error = operationFailure(hub.TaskResult{}, "operation_completed_result_unavailable").Error
		return out
	}
	out.Result = res
	out = redactShellReceipt(out, shell.Request{ReceiptRedaction: p.ReceiptRedaction, Env: p.Request.Env})
	if value != nil {
		if out.Result, err = value(out.Result); err != nil {
			return withheld()
		}
	}
	return out
}

// A spool is a run of sealed pieces. The number and the last mark are bound to
// each, so a reader notices a missing, moved or cut piece.
const workerSpoolPiece = 256 << 10

func workerSpoolAAD(id workerRunIdentity, stream string, index uint64, last bool) []byte {
	aad, _ := json.Marshal([]any{"gptadmin-detached-spool-v1", id, stream, index, last})
	return aad
}

type workerSpool struct {
	file   *os.File
	a      cipher.AEAD
	id     workerRunIdentity
	stream string
	index  uint64
	plain  []byte
}

func createWorkerSpool(root *os.Root, a cipher.AEAD, id workerRunIdentity, stream string) (io.WriteCloser, error) {
	f, err := root.OpenFile(stream+".spool", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	return &workerSpool{file: f, a: a, id: id, stream: stream, plain: make([]byte, 0, workerSpoolPiece)}, nil
}

func (w *workerSpool) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		if len(w.plain) == workerSpoolPiece {
			if err := w.seal(false); err != nil {
				return 0, err
			}
		}
		take := min(len(p), workerSpoolPiece-len(w.plain))
		w.plain = append(w.plain, p[:take]...)
		p = p[take:]
	}
	return n, nil
}

func (w *workerSpool) seal(last bool) error {
	piece := make([]byte, 5+w.a.NonceSize(), 5+w.a.NonceSize()+len(w.plain)+w.a.Overhead())
	nonce := piece[5:]
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return err
	}
	piece = w.a.Seal(piece, nonce, w.plain, workerSpoolAAD(w.id, w.stream, w.index, last))
	binary.BigEndian.PutUint32(piece, uint32(len(piece)-5))
	if last {
		piece[4] = 1
	}
	clear(w.plain)
	w.plain, w.index = w.plain[:0], w.index+1
	_, err := w.file.Write(piece)
	return err
}

func (w *workerSpool) Close() error {
	return errors.Join(w.seal(true), w.file.Close())
}

type workerSpoolReader struct {
	workerSpool
	in   *bufio.Reader
	rest []byte
	done bool
}

func openWorkerSpool(root *os.Root, a cipher.AEAD, id workerRunIdentity, stream string) (io.ReadCloser, error) {
	f, err := root.Open(stream + ".spool")
	if err != nil {
		return nil, err
	}
	return &workerSpoolReader{workerSpool: workerSpool{file: f, a: a, id: id, stream: stream}, in: bufio.NewReaderSize(f, workerSpoolPiece)}, nil
}

func (r *workerSpoolReader) Read(p []byte) (int, error) {
	for len(r.rest) == 0 {
		if r.done {
			return 0, io.EOF
		}
		var head [5]byte
		if _, err := io.ReadFull(r.in, head[:]); err != nil {
			return 0, errors.Join(io.ErrUnexpectedEOF, err)
		}
		size, n := int(binary.BigEndian.Uint32(head[:])), r.a.NonceSize()
		if size < n+r.a.Overhead() || size > n+workerSpoolPiece+r.a.Overhead() || head[4] > 1 {
			return 0, errors.New("invalid worker output record")
		}
		piece := make([]byte, size)
		if _, err := io.ReadFull(r.in, piece); err != nil {
			return 0, errors.Join(io.ErrUnexpectedEOF, err)
		}
		r.done = head[4] == 1
		plain, err := r.a.Open(piece[n:n], piece[:n], piece[n:], workerSpoolAAD(r.id, r.stream, r.index, r.done))
		if err != nil {
			return 0, err
		}
		r.rest, r.index = plain, r.index+1
	}
	n := copy(p, r.rest)
	r.rest = r.rest[n:]
	return n, nil
}

func (r *workerSpoolReader) Close() error { return r.file.Close() }
