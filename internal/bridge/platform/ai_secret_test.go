package platform

import (
	"context"
	"testing"
)

func TestAISessionSecretEndsWithRunner(t *testing.T) {
	s := NewAISecrets()
	key := []byte("sk-session-private")
	ref, err := s.SaveSession(context.Background(), "config-service", key)
	if err != nil {
		t.Fatal(err)
	}
	key[0] = 'x'
	got, err := s.Load(context.Background(), ref)
	if err != nil || string(got) != "sk-session-private" {
		t.Fatalf("session lookup failed: %v", err)
	}
	got[0] = 'x'
	got, err = s.Load(context.Background(), ref)
	if err != nil || string(got) != "sk-session-private" {
		t.Fatal("caller mutated stored key")
	}
	other := NewAISecrets()
	if _, err = other.Load(context.Background(), ref); err == nil {
		t.Fatal("new runner read old session")
	}
	s.Close()
	if _, err = s.Load(context.Background(), ref); err == nil {
		t.Fatal("closed runner retained key")
	}
}
