//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type rotationRepoStub struct {
	updateFieldsAPIKeyRepoStub
	afterWrite func()
	writeErr   error
}

func (r *rotationRepoStub) GetByKeyForAuth(_ context.Context, key string) (*APIKey, error) {
	if key != r.key.Key {
		return nil, ErrAPIKeyNotFound
	}
	clone := *r.key
	return &clone, nil
}

func (r *rotationRepoStub) Update(ctx context.Context, key *APIKey, fields APIKeyUpdateFields) error {
	if err := r.updateFieldsAPIKeyRepoStub.Update(ctx, key, fields); err != nil {
		return err
	}
	if r.writeErr != nil {
		return r.writeErr
	}
	r.key = key
	r.afterWrite()
	return nil
}

type rotationCacheStub struct {
	authCacheStub
	published []string
}

func (c *rotationCacheStub) DeleteAuthCache(ctx context.Context, digest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.authCacheStub.DeleteAuthCache(ctx, digest)
}

func (c *rotationCacheStub) PublishAuthCacheInvalidation(ctx context.Context, digest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.published = append(c.published, digest)
	return nil
}

func TestAPIKeyRotationInvalidatesOldCredentialAfterDisconnect(t *testing.T) {
	ctx, disconnect := context.WithCancel(context.Background())
	defer disconnect()
	groupID := int64(3)
	old := &APIKey{
		ID: 12, UserID: 7, Key: "sk-rotation-test", GroupID: &groupID, Status: StatusActive,
		User: &User{ID: 7, Status: StatusActive, Role: RoleUser},
	}
	repo := &rotationRepoStub{
		updateFieldsAPIKeyRepoStub: updateFieldsAPIKeyRepoStub{key: old},
		afterWrite:                 disconnect,
	}
	cache := &rotationCacheStub{}
	cfg := &config.Config{APIKeyAuth: config.APIKeyAuthCacheConfig{L1Size: 1000, L1TTLSeconds: 60, L2TTLSeconds: 60}}
	cfg.Default.APIKeyPrefix = "test-"
	svc := NewAPIKeyService(repo, nil, nil, nil, nil, cache, cfg)
	t.Cleanup(svc.authCacheL1.Close)
	digest := svc.authCacheKey(old.Key)
	_, err := svc.GetByKey(ctx, old.Key)
	require.NoError(t, err)
	svc.authCacheL1.Wait()
	stale, hit := svc.authCacheL1.Get(digest)
	require.True(t, hit)
	previous, ok := stale.(*APIKeyAuthCacheEntry)
	require.True(t, ok)

	rotated, err := svc.Rotate(ctx, old.ID, old.UserID, groupID, digest)
	require.NoError(t, err)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Equal(t, []APIKeyUpdateFields{{PreviousKey: old.Key}}, repo.updateFields)
	require.Equal(t, []string{digest}, cache.deleteAuthKeys)
	require.Contains(t, cache.published, digest)
	require.Equal(t, old.GroupID, rotated.GroupID)
	require.Regexp(t, "^test-[0-9a-f]{64}$", rotated.Key)

	_, err = svc.GetByKey(context.Background(), old.Key)
	require.ErrorIs(t, err, ErrAPIKeyNotFound)
	fresh, err := svc.GetByKey(context.Background(), rotated.Key)
	require.NoError(t, err)
	require.Equal(t, old.ID, fresh.ID)

	// A pre-commit lookup can finish after eviction and refill either cache.
	peer := NewAPIKeyService(repo, nil, nil, nil, nil, cache, cfg)
	t.Cleanup(peer.authCacheL1.Close)
	for _, msg := range cache.published {
		peer.invalidateLocalAuthCache(msg)
	}
	for _, server := range []*APIKeyService{svc, peer} {
		server.setAuthCacheL1(digest, previous)
		server.authCacheL1.Wait()
		_, err = server.GetByKey(context.Background(), old.Key)
		require.ErrorIs(t, err, ErrAPIKeyNotFound)
	}
}

type offlineRotationCache struct{ rotationCacheStub }

func (c *offlineRotationCache) DeleteAuthCache(context.Context, string) error {
	return errors.New("redis unavailable")
}

func TestAPIKeyRotationDoesNotReportSuccessWhenInvalidationFails(t *testing.T) {
	groupID := int64(3)
	old := &APIKey{ID: 12, UserID: 7, GroupID: &groupID, Key: "sk-before", Status: StatusActive}
	repo := &rotationRepoStub{updateFieldsAPIKeyRepoStub: updateFieldsAPIKeyRepoStub{key: old}, afterWrite: func() {}}
	cache := &offlineRotationCache{}
	svc := NewAPIKeyService(repo, nil, nil, nil, nil, cache, &config.Config{})
	result, err := svc.Rotate(context.Background(), old.ID, old.UserID, groupID, svc.authCacheKey(old.Key))
	require.Error(t, err)
	require.Nil(t, result)
	require.NotEqual(t, old.Key, repo.key.Key)
	require.NotEmpty(t, cache.published)
}

func TestAPIKeyRotationRejectsUnusableActiveKey(t *testing.T) {
	groupID := int64(3)
	expired := time.Now().Add(-time.Minute)
	for _, tc := range []struct {
		name      string
		expiresAt *time.Time
		used      float64
		want      error
	}{
		{"expired", &expired, 0, ErrAPIKeyExpired},
		{"quota reached", nil, 10, ErrAPIKeyQuotaExhausted},
		{"quota exceeded", nil, 11, ErrAPIKeyQuotaExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := &APIKey{ID: 12, UserID: 7, Key: "sk-unusable", Status: StatusActive,
				GroupID: &groupID, ExpiresAt: tc.expiresAt, Quota: 10, QuotaUsed: tc.used}
			repo := &updateFieldsAPIKeyRepoStub{key: old}
			cache := &authCacheStub{}
			svc := NewAPIKeyService(repo, nil, nil, nil, nil, cache, &config.Config{})
			key, err := svc.Rotate(context.Background(), old.ID, old.UserID, groupID, svc.authCacheKey(old.Key))
			require.ErrorIs(t, err, tc.want)
			require.Nil(t, key)
			require.Empty(t, repo.updateFields)
			require.Empty(t, cache.deleteAuthKeys)
		})
	}
}

func TestAPIKeyRotationFailedWriteDoesNotInvalidateOrExposeCredentials(t *testing.T) {
	groupID := int64(3)
	old := &APIKey{ID: 12, UserID: 7, GroupID: &groupID, Key: "sk-rotation-failure-test", Status: StatusActive}
	repo := &rotationRepoStub{updateFieldsAPIKeyRepoStub: updateFieldsAPIKeyRepoStub{key: old}}
	cache := &rotationCacheStub{}
	svc := NewAPIKeyService(repo, nil, nil, nil, nil, cache, &config.Config{})
	for _, tc := range []struct{ cause, want error }{
		{errors.New("database error: " + old.Key), ErrAPIKeyRotationFailed},
		{ErrAPIKeyNotFound, ErrAPIKeyRotationConflict},
	} {
		repo.writeErr = tc.cause
		key, err := svc.Rotate(context.Background(), old.ID, old.UserID, groupID, svc.authCacheKey(old.Key))
		require.Nil(t, key)
		require.ErrorIs(t, err, tc.want)
		require.NotContains(t, err.Error(), old.Key)
		require.Empty(t, cache.deleteAuthKeys)
		require.Empty(t, cache.published)
	}
}
