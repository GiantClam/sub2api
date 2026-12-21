//go:build unit

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestAPIKeyRotationConditionalUpdate(t *testing.T) {
	repo, client := newAPIKeyRepoSQLite(t)
	ctx := context.Background()
	owner := mustCreateAPIKeyRepoUser(t, ctx, client, "rotation@example.test")
	group, err := client.Group.Create().SetName("rotation").Save(ctx)
	require.NoError(t, err)
	now := time.Now().Truncate(time.Second)
	row, err := client.APIKey.Create().
		SetUserID(owner.ID).SetGroupID(group.ID).SetKey("sk-before").SetName("keep").
		SetStatus(service.StatusActive).SetExpiresAt(now.Add(time.Hour)).SetLastUsedAt(now).
		SetIPWhitelist([]string{"192.0.2.0/24"}).SetIPBlacklist([]string{"192.0.2.5"}).
		SetQuota(50).SetQuotaUsed(20).
		SetRateLimit5h(10).SetRateLimit1d(20).SetRateLimit7d(30).
		SetUsage5h(1).SetUsage1d(2).SetUsage7d(3).
		SetWindow5hStart(now).SetWindow1dStart(now).SetWindow7dStart(now).
		Save(ctx)
	require.NoError(t, err)
	update := service.APIKey{ID: row.ID, UserID: owner.ID, Key: "sk-after", GroupID: &group.ID}
	fields := service.APIKeyUpdateFields{PreviousKey: row.Key}

	// Each guard must still hold at write time, even if the service read a valid row.
	wrongID := update
	wrongID.ID++
	wrongOwner := update
	wrongOwner.UserID++
	wrongGroup := update
	otherGroupID := group.ID + 1
	wrongGroup.GroupID = &otherGroupID
	for _, invalid := range []service.APIKey{wrongID, wrongOwner, wrongGroup} {
		require.ErrorIs(t, repo.Update(ctx, &invalid, fields), service.ErrAPIKeyNotFound)
	}
	require.NoError(t, client.APIKey.UpdateOneID(row.ID).ClearGroupID().Exec(ctx))
	require.ErrorIs(t, repo.Update(ctx, &update, fields), service.ErrAPIKeyNotFound)
	require.NoError(t, client.APIKey.UpdateOneID(row.ID).SetGroupID(group.ID).Exec(ctx))
	require.NoError(t, client.APIKey.UpdateOneID(row.ID).SetStatus(service.StatusAPIKeyDisabled).Exec(ctx))
	require.ErrorIs(t, repo.Update(ctx, &update, fields), service.ErrAPIKeyNotFound)
	require.NoError(t, client.APIKey.UpdateOneID(row.ID).SetStatus(service.StatusActive).
		SetExpiresAt(now.Add(-time.Minute)).Exec(ctx))
	require.ErrorIs(t, repo.Update(ctx, &update, fields), service.ErrAPIKeyNotFound)
	require.NoError(t, client.APIKey.UpdateOneID(row.ID).SetExpiresAt(now.Add(time.Hour)).
		SetQuotaUsed(50).Exec(ctx))
	require.ErrorIs(t, repo.Update(ctx, &update, fields), service.ErrAPIKeyNotFound)
	require.NoError(t, client.APIKey.UpdateOneID(row.ID).SetQuotaUsed(20).Exec(ctx))
	require.NoError(t, client.APIKey.UpdateOneID(row.ID).
		AddQuotaUsed(2).AddUsage5h(2).Exec(ctx))

	before, err := client.APIKey.Get(ctx, row.ID)
	require.NoError(t, err)
	require.NoError(t, repo.Update(ctx, &update, fields))
	// An ordinary edit that started before the rotation must not return the
	// old credential or leave the new credential's cached permissions stale.
	staleEdit := service.APIKey{ID: row.ID, UserID: owner.ID, Key: row.Key, Status: service.StatusAPIKeyDisabled}
	require.ErrorIs(t, repo.Update(ctx, &staleEdit, service.APIKeyUpdateFields{Status: true}), service.ErrAPIKeyNotFound)
	// Another writer with the same old key must lose.
	loser := update
	loser.Key = "sk-loser"
	require.ErrorIs(t, repo.Update(ctx, &loser, fields), service.ErrAPIKeyNotFound)
	after, err := client.APIKey.Get(ctx, row.ID)
	require.NoError(t, err)
	want := apiKeyEntityToService(before)
	want.Key, want.UpdatedAt = update.Key, after.UpdatedAt
	require.Equal(t, want, apiKeyEntityToService(after))
	_, err = repo.GetByKey(ctx, row.Key)
	require.ErrorIs(t, err, service.ErrAPIKeyNotFound)

	require.NoError(t, client.APIKey.UpdateOneID(row.ID).SetDeletedAt(now).Exec(ctx))
	require.ErrorIs(t, repo.Update(ctx, &loser, service.APIKeyUpdateFields{PreviousKey: update.Key}), service.ErrAPIKeyNotFound)

	unlimited := &service.APIKey{UserID: owner.ID, GroupID: &group.ID, Key: "sk-unlimited", Name: "unlimited", Status: service.StatusActive, QuotaUsed: 88}
	require.NoError(t, repo.Create(ctx, unlimited))
	original := unlimited.Key
	unlimited.Key = "sk-replacement"
	require.NoError(t, repo.Update(ctx, unlimited, service.APIKeyUpdateFields{PreviousKey: original}))
	stored, err := client.APIKey.Get(ctx, unlimited.ID)
	require.NoError(t, err)
	require.Equal(t, unlimited.Key, stored.Key)
	require.Equal(t, unlimited.QuotaUsed, stored.QuotaUsed)
}
