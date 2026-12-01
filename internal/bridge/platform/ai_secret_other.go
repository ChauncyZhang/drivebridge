//go:build (!darwin && !windows) || (darwin && !cgo)

package platform

import "context"

func loadAISecret(context.Context, string) ([]byte, error) { return nil, ErrAISecretUnavailable }
func saveAISecret(context.Context, string, []byte) error   { return ErrAISecretUnavailable }
func deleteAISecret(context.Context, string) error         { return ErrAISecretUnavailable }
