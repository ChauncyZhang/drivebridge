package platform

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// Local keys are deliberately plaintext. The reference is configuration-scoped;
// it never supplies a path and is safe to include in the private settings file.
func localAIKeyPath(dir, ref string) (string, error) {
	if !filepath.IsAbs(dir) || !strings.HasPrefix(ref, "local:") {
		return "", ErrAISecretUnavailable
	}
	id := strings.TrimPrefix(ref, "local:")
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id {
		return "", ErrAISecretUnavailable
	}
	return filepath.Join(dir, id+".key"), nil
}
func NewAISecretsWithLocalDir(dir string) *AISecrets {
	s := NewAISecrets()
	s.localDir = dir
	return s
}
func SaveLocalAISecret(ctx context.Context, dir, ref string, key []byte) (err error) {
	if err = ctx.Err(); err != nil {
		return err
	}
	path, err := localAIKeyPath(dir, ref)
	if err != nil || !validAISecret(key) {
		return ErrAISecretUnavailable
	}
	if EnsurePrivateDir(dir) != nil || CheckNoSymlinks(path) != nil {
		return ErrAISecretUnavailable
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return ErrAISecretUnavailable
	}
	defer func() {
		if err != nil {
			_ = os.Remove(path)
		}
	}()
	if SecurePrivate(path, false) != nil {
		_ = f.Close()
		return ErrAISecretUnavailable
	}
	_, err = f.Write(key)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		err = SyncDir(dir)
	}
	if err != nil {
		return ErrAISecretUnavailable
	}
	return nil
}
func loadLocalAISecret(ctx context.Context, dir, ref string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := localAIKeyPath(dir, ref)
	if err != nil || CheckNoSymlinks(path) != nil {
		return nil, ErrAISecretUnavailable
	}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, ErrAISecretMissing
	}
	if err != nil {
		return nil, ErrAISecretUnavailable
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, ErrAISecretUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(f, 2561))
	if err != nil || !validAISecret(raw) {
		clear(raw)
		return nil, ErrAISecretUnavailable
	}
	return raw, nil
}
func DeleteLocalAISecret(ctx context.Context, dir, ref string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path, err := localAIKeyPath(dir, ref)
	if err != nil || CheckNoSymlinks(path) != nil {
		return ErrAISecretUnavailable
	}
	err = os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return ErrAISecretUnavailable
	}
	if SyncDir(dir) != nil {
		return ErrAISecretUnavailable
	}
	return nil
}
