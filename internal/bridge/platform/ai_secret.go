package platform

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
)

var ErrAISecretUnavailable = errors.New("AI secret storage unavailable")
var ErrAISecretMissing = errors.New("AI secret missing")

// AISecrets owns session keys in one runner. OS keys use a separate namespace.
type AISecrets struct {
	mu       sync.Mutex
	session  map[string][]byte
	closed   bool
	localDir string
}

func NewAISecrets() *AISecrets { return &AISecrets{session: map[string][]byte{}} }
func validAISecretRef(ref string) bool {
	return strings.HasPrefix(ref, "ai/") && len(ref) > 3 && len(ref) <= 256 && !strings.ContainsAny(ref, "\x00\r\n")
}
func validAISecret(value []byte) bool {
	return len(value) > 0 && len(value) <= 2560 && !strings.ContainsAny(string(value), "\x00\r\n")
}
func (s *AISecrets) SaveSession(ctx context.Context, scope string, value []byte) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !validAISecret(value) || scope == "" {
		return "", ErrAISecretUnavailable
	}
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", ErrAISecretUnavailable
	}
	ref := "session:" + hex.EncodeToString(nonce[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", ErrAISecretUnavailable
	}
	s.session[ref] = append([]byte(nil), value...)
	return ref, nil
}
func (s *AISecrets) Load(ctx context.Context, ref string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrAISecretUnavailable
	}
	if strings.HasPrefix(ref, "session:") {
		key, ok := s.session[ref]
		if !ok {
			return nil, ErrAISecretMissing
		}
		return append([]byte(nil), key...), nil
	}
	if strings.HasPrefix(ref, "local:") {
		return loadLocalAISecret(ctx, s.localDir, ref)
	}
	if !validAISecretRef(ref) {
		return nil, ErrAISecretMissing
	}
	return loadAISecret(ctx, ref)
}
func (s *AISecrets) DeleteSession(ref string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.session[ref])
	delete(s.session, ref)
}
func (s *AISecrets) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ref, key := range s.session {
		clear(key)
		delete(s.session, ref)
	}
	s.closed = true
}
func SaveAISecret(ctx context.Context, ref string, value []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validAISecretRef(ref) || !validAISecret(value) {
		return ErrAISecretUnavailable
	}
	return saveAISecret(ctx, ref, value)
}
func DeleteAISecret(ctx context.Context, ref string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validAISecretRef(ref) {
		return ErrAISecretMissing
	}
	return deleteAISecret(ctx, ref)
}
