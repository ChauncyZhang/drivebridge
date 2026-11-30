package manager

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
)

func TestAIBudgetUsageIPCExposesOnlyAggregateLedger(t *testing.T) {
	m, _, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	s := config.DefaultAISettings()
	s.Budgets.DailyCalls = 7
	s.SecretRef = "local:private-reference"
	if _, err := config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), s.Revision, s); err != nil {
		t.Fatal(err)
	}
	root, err := m.aiRoot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(root)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	now := time.Now()
	next := now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	for _, date := range []time.Time{now, next} {
		id, err := repo.ReserveCall(ctx, "private-cycle", "diagnose", s.Budgets, date)
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.FinishCall(ctx, id, ai.Usage{InputTokens: 15, OutputTokens: 7}, date); err != nil {
			t.Fatal(err)
		}
	}
	closeServer, err := m.serveAI(ctx, root, repo, nil, &ai.Runner{Repository: repo})
	if err != nil {
		t.Fatal(err)
	}
	defer closeServer()
	out, err := m.AIControl(ctx, "budget-usage", nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["day_utc"] != now.UTC().Format("2006-01-02") && fields["day_utc"] != next.Format("2006-01-02") {
		t.Fatalf("unexpected UTC ledger date: %v", fields["day_utc"])
	}
	if len(fields) != 9 || fields["used"] != float64(1) || fields["limit"] != float64(7) ||
		fields["remaining"] != float64(6) || fields["input_tokens"] != "15" || fields["output_tokens"] != "7" {
		t.Fatalf("public budget response was not the aggregate: %s", raw)
	}
	if _, err := m.aiDispatch(httptest.NewRequest(http.MethodPost, "/budget-usage", nil), repo, nil, nil); err == nil {
		t.Fatal("read-only budget route accepted POST")
	}
}
