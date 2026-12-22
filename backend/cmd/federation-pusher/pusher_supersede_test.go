//go:build unit || !integration

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	dbent "github.com/LuckyKuang/sub2api-plus/ent"
	"github.com/LuckyKuang/sub2api-plus/internal/federation"
	"github.com/stretchr/testify/require"
)

func insertSnapshotFor(t *testing.T, ctx context.Context, client *dbent.Client, aggregateID, status string, balance float64) *dbent.FederationOutbox {
	t.Helper()
	payload, err := json.Marshal(outboxBalancePayload{ID: 1, Email: "user" + aggregateID + "@example.com", Balance: balance})
	require.NoError(t, err)
	row, err := client.FederationOutbox.Create().
		SetAggregateType("user").
		SetAggregateID(aggregateID).
		SetEventType("balance.snapshot").
		SetPayload(string(payload)).
		SetStatus(status).
		Save(ctx)
	require.NoError(t, err)
	return row
}

func requireOutboxStatus(t *testing.T, ctx context.Context, client *dbent.Client, id int64, want string) {
	t.Helper()
	got, err := client.FederationOutbox.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, want, got.Status, "row %d", id)
}

// A busy user's backlog must collapse to its newest snapshot, even when it is
// larger than a batch, so another user's top-up behind it is delivered in the
// same poll.
func TestPusher_DeliversOnlyNewestSnapshotPerUser(t *testing.T) {
	ctx := context.Background()
	client := newPusherTestClient(t)

	var stale []*dbent.FederationOutbox
	for i := 0; i < 25; i++ {
		stale = append(stale, insertSnapshotFor(t, ctx, client, "20", "pending", float64(100-i)))
	}
	upsert := insertOutboxRow(t, ctx, client, "user20@example.com", "active")
	newest := insertSnapshotFor(t, ctx, client, "20", "pending", 42)
	topUp := insertSnapshotFor(t, ctx, client, "21", "pending", 1500)

	var balances []float64
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		jsonOK(w, map[string]string{"access_token": "test-token"})
	})
	mux.HandleFunc("/api/v1/admin/users", func(w http.ResponseWriter, r *http.Request) {
		jsonOK(w, map[string]any{"items": []federation.RemoteUser{
			{ID: 20, Email: "user20@example.com", Status: "active"},
			{ID: 21, Email: "user21@example.com", Status: "active"},
		}})
	})
	setBalance := func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Balance float64 `json:"balance"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		balances = append(balances, body.Balance)
		jsonOK(w, map[string]any{})
	}
	mux.HandleFunc("/api/v1/admin/users/20/balance", setBalance)
	mux.HandleFunc("/api/v1/admin/users/21/balance", setBalance)
	server := httptest.NewServer(mux)
	defer server.Close()

	p := newTestPusher(t, client, server.URL)
	require.NoError(t, p.runOnce(ctx))

	require.Equal(t, []float64{42, 1500}, balances)
	for _, row := range stale {
		requireOutboxStatus(t, ctx, client, row.ID, "superseded")
	}
	requireOutboxStatus(t, ctx, client, upsert.ID, "delivered")
	requireOutboxStatus(t, ctx, client, newest.ID, "delivered")
	requireOutboxStatus(t, ctx, client, topUp.ID, "delivered")
}

// An old snapshot waiting out its backoff must not be delivered after a newer
// one already was: that would roll the overseas balance back.
func TestPusher_RetryingSnapshotSupersededByDeliveredOne(t *testing.T) {
	ctx := context.Background()
	client := newPusherTestClient(t)
	old := insertSnapshotFor(t, ctx, client, "20", "pending", 100)
	require.NoError(t, client.FederationOutbox.UpdateOneID(old.ID).
		SetAttempts(1).SetNextRetryAt(time.Now().Add(-time.Second)).Exec(ctx))
	crashed := insertSnapshotFor(t, ctx, client, "20", "in_flight", 90)
	insertSnapshotFor(t, ctx, client, "20", "delivered", 80)

	rows, err := newTestPusher(t, client, "http://unused.invalid").claimBatch(ctx)
	require.NoError(t, err)
	require.Empty(t, rows)
	requireOutboxStatus(t, ctx, client, old.ID, "superseded")
	requireOutboxStatus(t, ctx, client, crashed.ID, "superseded")
}

// A failed snapshot is never delivered, so it must not retire an older one,
// and it stays failed for manual review.
func TestPusher_FailedSnapshotDoesNotSupersede(t *testing.T) {
	ctx := context.Background()
	client := newPusherTestClient(t)
	old := insertSnapshotFor(t, ctx, client, "20", "pending", 100)
	failed := insertSnapshotFor(t, ctx, client, "20", "failed", 90)

	rows, err := newTestPusher(t, client, "http://unused.invalid").claimBatch(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, old.ID, rows[0].ID)
	requireOutboxStatus(t, ctx, client, failed.ID, "failed")
}
