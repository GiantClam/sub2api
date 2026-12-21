package service

import (
	"context"
	"crypto/subtle"
	"errors"
	"regexp"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const rotationInvalidationPrefix = "rotated:"

var (
	apiKeyFingerprintPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	ErrAPIKeyRotationConflict = infraerrors.Conflict("API_KEY_ROTATION_CONFLICT", "API key changed or is no longer active")
	ErrAPIKeyRotationFailed   = infraerrors.InternalServer("API_KEY_ROTATION_FAILED", "Failed to rotate API key")
)

// Rotate replaces only the credential, provided the caller still owns the active key they saw.
func (s *APIKeyService) Rotate(ctx context.Context, id, userID, groupID int64, currentKeySHA256 string) (*APIKey, error) {
	if id <= 0 || userID <= 0 || groupID <= 0 || !apiKeyFingerprintPattern.MatchString(currentKeySHA256) {
		return nil, infraerrors.BadRequest("INVALID_API_KEY_ROTATION", "Invalid API key rotation request")
	}
	current, err := s.apiKeyRepo.GetByID(ctx, id)
	if errors.Is(err, ErrAPIKeyNotFound) {
		return nil, ErrAPIKeyNotFound
	}
	if err != nil {
		return nil, ErrAPIKeyRotationFailed
	}
	if current.UserID != userID {
		return nil, ErrInsufficientPerms
	}
	if current.GroupID == nil || *current.GroupID != groupID || !current.IsActive() || current.Key == "" ||
		subtle.ConstantTimeCompare([]byte(s.authCacheKey(current.Key)), []byte(currentKeySHA256)) != 1 {
		return nil, ErrAPIKeyRotationConflict
	}
	if err := s.CheckAPIKeyQuotaAndExpiry(current); err != nil {
		return nil, err
	}

	next, err := s.GenerateKey()
	if err != nil {
		return nil, ErrAPIKeyRotationFailed
	}
	rotated := *current
	rotated.Key = next
	err = s.apiKeyRepo.Update(ctx, &rotated, APIKeyUpdateFields{PreviousKey: current.Key})
	if errors.Is(err, ErrAPIKeyNotFound) {
		return nil, ErrAPIKeyRotationConflict
	}
	if err != nil {
		// Persistence errors may contain credentials. Do not attach them to the public error.
		return nil, ErrAPIKeyRotationFailed
	}

	// The write has committed even if the client disconnects before receiving the response.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	// Also send the ordinary eviction for instances still on the previous version.
	message := rotationInvalidationPrefix + currentKeySHA256
	s.invalidateLocalAuthCache(message)
	err = s.deleteAuthCache(cleanupCtx, currentKeySHA256)
	if s.cache != nil {
		err = errors.Join(err, s.cache.PublishAuthCacheInvalidation(cleanupCtx, message))
	}
	if err != nil {
		// The database outbox retries eviction. The client must reload, not repeat the write.
		return nil, infraerrors.ServiceUnavailable("API_KEY_ROTATION_PENDING", "API key changed, reload to check the current key")
	}
	return &rotated, nil
}
