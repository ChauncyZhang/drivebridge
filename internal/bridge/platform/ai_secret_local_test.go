package platform

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestAILocalSecretSurvivesRestartAndStaysInConfiguration(t *testing.T) {
	ctx := context.Background()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ref := "local:9c861a54-558d-49df-ae73-dcd08c728516"
	key := []byte("synthetic-local-api-secret")
	if err := SaveLocalAISecret(ctx, dir, ref, key); err != nil {
		t.Fatal(err)
	}
	s := NewAISecretsWithLocalDir(dir)
	got, err := s.Load(ctx, ref)
	s.Close()
	if err != nil || string(got) != string(key) {
		t.Fatalf("local lookup failed: %v", err)
	}
	fresh := NewAISecretsWithLocalDir(dir)
	defer fresh.Close()
	got, err = fresh.Load(ctx, ref)
	if err != nil || string(got) != string(key) {
		t.Fatalf("restart lost key: %v", err)
	}
	other := NewAISecretsWithLocalDir(t.TempDir())
	defer other.Close()
	if _, err := other.Load(ctx, ref); err == nil {
		t.Fatal("cross-configuration access")
	}
	if err := SaveLocalAISecret(ctx, dir, ref, []byte("replacement")); err == nil {
		t.Fatal("existing immutable key overwritten")
	}
	if err := DeleteLocalAISecret(ctx, dir, ref); err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Load(ctx, ref); err == nil {
		t.Fatal("deleted key remained available")
	}
}
func TestAILocalSecretRejectsTraversalAndLinks(t *testing.T) {
	ctx := context.Background()
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	for _, ref := range []string{"local:../outside", "local:", "ai/old", "local:not-uuid"} {
		if err := SaveLocalAISecret(ctx, dir, ref, []byte("synthetic")); err == nil {
			t.Fatal("accepted invalid reference")
		}
	}
	ref := "local:9c861a54-558d-49df-ae73-dcd08c728516"
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "9c861a54-558d-49df-ae73-dcd08c728516.key")); err != nil {
		t.Skip(err)
	}
	s := NewAISecretsWithLocalDir(dir)
	defer s.Close()
	if _, err := s.Load(ctx, ref); err == nil {
		t.Fatal("followed key symlink")
	}
}
