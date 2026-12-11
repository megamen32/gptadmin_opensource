package hub

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"time"
)

var errFileShareGone = errors.New("file share missing, expired or revoked")

type fileShareGrant struct {
	ID, Owner, Target, Path, Name string
	Upstream                      string
	Credential, Digest, SourceURL string
	CopySource, CopySourcePath    string
	Roots                         *[]string
	Size, Mtime, Expires, MaxSize int64
	Upload, Overwrite, SingleUse  bool
	OwnerClass                    bool
}

type fileShareStore struct {
	mu   sync.Mutex
	path string
}

type fileShareState struct {
	Key    []byte
	Grants map[string]fileShareGrant
}

func (s *fileShareStore) read() (fileShareState, error) {
	var state fileShareState
	data, err := os.ReadFile(s.path)
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return state, err
	}
	if len(state.Key) != 32 || state.Grants == nil {
		return state, errors.New("invalid file share state")
	}
	return state, nil
}

func (s *fileShareStore) write(state fileShareState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return writeAccessProfilesStateAtomic(s.path, data)
}

func fileShareSignature(key []byte, grant fileShareGrant) string {
	payload, _ := json.Marshal(grant)
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *fileShareStore) issue(grant fileShareGrant, now time.Time) (fileShareGrant, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.read()
	if errors.Is(err, os.ErrNotExist) {
		state = fileShareState{Key: make([]byte, 32), Grants: make(map[string]fileShareGrant)}
		rand.Read(state.Key)
	} else if err != nil {
		return fileShareGrant{}, "", err
	}
	for id, entry := range state.Grants {
		if entry.Expires <= now.Unix() {
			delete(state.Grants, id)
		}
	}
	if grant.Expires <= now.Unix() || len(state.Grants) >= 1000 {
		return fileShareGrant{}, "", errors.New("invalid expiry or file share capacity reached")
	}
	grant.ID = rand.Text()
	state.Grants[grant.ID] = grant
	if err := s.write(state); err != nil {
		return fileShareGrant{}, "", err
	}
	return grant, grant.ID + "." + fileShareSignature(state.Key, grant), nil
}

func (s *fileShareStore) lookup(token string, now time.Time) (fileShareGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.read()
	if errors.Is(err, os.ErrNotExist) {
		return fileShareGrant{}, errFileShareGone
	}
	if err != nil {
		return fileShareGrant{}, err
	}
	id, signature, ok := strings.Cut(token, ".")
	grant, present := state.Grants[id]
	if !ok || !present || grant.Expires <= now.Unix() || !hmac.Equal([]byte(signature), []byte(fileShareSignature(state.Key, grant))) {
		return fileShareGrant{}, errFileShareGone
	}
	return grant, nil
}

func (s *fileShareStore) revoke(owner, id string) error {
	_, err := s.withdraw(owner, id)
	return err
}

func (s *fileShareStore) withdraw(owner, id string) (fileShareGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.read()
	if errors.Is(err, os.ErrNotExist) {
		return fileShareGrant{}, nil
	}
	if err != nil {
		return fileShareGrant{}, err
	}
	if grant, ok := state.Grants[id]; ok && grant.Owner == owner {
		delete(state.Grants, id)
		return grant, s.write(state)
	}
	return fileShareGrant{}, nil
}

// fileShareNextStep builds a command for a local bash sandbox. Prefixing the
// filename keeps curl's special single-character stdin/stdout names literal.
func fileShareNextStep(grant fileShareGrant, link string) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	name := quote("./" + grant.Name)
	if grant.Upload {
		return "curl --globoff --fail --upload-file " + name + " --url " + quote(link)
	}
	return "curl -fL -C - -o " + name + " --url " + quote(link)
}

func (s *fileShareStore) list(owner string, now time.Time) ([]map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := []map[string]any{}
	state, err := s.read()
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	for _, grant := range state.Grants {
		if grant.Owner == owner && grant.Expires > now.Unix() && grant.Credential == "" {
			result = append(result, map[string]any{"id": grant.ID, "target": grant.Target, "path": grant.Path,
				"name": grant.Name, "upload": grant.Upload, "size": grant.Size, "expires_at": time.Unix(grant.Expires, 0).UTC()})
		}
	}
	return result, nil
}
