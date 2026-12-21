//go:build unit

package routes

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type rotationRouteRepo struct {
	service.APIKeyRepository
	key      service.APIKey
	readErr  error
	writeErr error
	writes   int
}

func (r *rotationRouteRepo) GetByID(_ context.Context, id int64) (*service.APIKey, error) {
	if id != r.key.ID {
		return nil, service.ErrAPIKeyNotFound
	}
	return &r.key, r.readErr
}

func (r *rotationRouteRepo) Update(_ context.Context, key *service.APIKey, _ service.APIKeyUpdateFields) error {
	r.writes++
	if r.writeErr != nil {
		return r.writeErr
	}
	r.key = *key
	return nil
}

func TestAPIKeyRotationRoute(t *testing.T) {
	const oldKey = "sk-rotation-route-test"
	fingerprint := fmt.Sprintf("%x", sha256.Sum256([]byte(oldKey)))
	body := func(digest string) string { return fmt.Sprintf(`{"group_id":3,"current_key_sha256":%q}`, digest) }
	valid := body(fingerprint)
	groupID := int64(3)
	repo := &rotationRouteRepo{key: service.APIKey{ID: 42, UserID: 7, GroupID: &groupID, Key: oldKey, Status: service.StatusActive}}
	svc := service.NewAPIKeyService(repo, nil, nil, nil, nil, nil, &config.Config{})
	h := &handler.Handlers{APIKey: handler.NewAPIKeyHandler(svc)}
	router := gin.New()
	var userID int64
	RegisterUserRoutes(router.Group("/api/v1"), h, func(c *gin.Context) {
		if userID != 0 {
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: userID})
		}
		c.Next()
	}, func(c *gin.Context) { c.Next() }, nil, nil)

	request := func(id, payload string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/keys/"+id+"/rotate", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, want, w.Code)
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		require.NotContains(t, w.Body.String(), oldKey)
		require.NotContains(t, w.Body.String(), fingerprint)
		require.NotContains(t, w.Body.String(), "database detail")
		return w
	}

	request("42", valid, http.StatusUnauthorized)
	userID = 8
	request("42", valid, http.StatusForbidden)
	userID = 7
	for _, id := range []string{"0", "-1", "+42", "1.2", "x", "9223372036854775808"} {
		request(id, valid, http.StatusBadRequest)
	}
	for _, payload := range []string{"{", "{}", body(fingerprint[:63]), body(fingerprint + "0"),
		body(strings.ToUpper(fingerprint)), body(strings.Repeat("g", 64)), body(oldKey)} {
		request("42", payload, http.StatusBadRequest)
	}
	request("42", fmt.Sprintf(`{"current_key_sha256":%q}`, fingerprint), http.StatusBadRequest)
	for _, group := range []string{"null", "0", "-1", "3.5", `"3"`, "9223372036854775808"} {
		request("42", fmt.Sprintf(`{"group_id":%s,"current_key_sha256":%q}`, group, fingerprint), http.StatusBadRequest)
	}
	groupID = 4
	request("42", valid, http.StatusConflict)
	repo.key.GroupID = nil
	request("42", valid, http.StatusConflict)
	groupID = 3
	repo.key.GroupID = &groupID
	request("41", valid, http.StatusNotFound)
	request("42", body(strings.Repeat("0", 64)), http.StatusConflict)
	repo.key.Status = service.StatusAPIKeyDisabled
	request("42", valid, http.StatusConflict)
	repo.key.Status = service.StatusActive
	repo.readErr = errors.New("database detail " + oldKey)
	request("42", valid, http.StatusInternalServerError)
	require.Zero(t, repo.writes)

	repo.readErr, repo.writeErr = nil, repo.readErr
	request("42", valid, http.StatusInternalServerError)
	require.Equal(t, oldKey, repo.key.Key)
	repo.writeErr = nil
	w := request("42", valid, http.StatusOK)
	var response struct {
		Code int            `json:"code"`
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.Zero(t, response.Code)
	require.Regexp(t, `^sk-[0-9a-f]{64}$`, repo.key.Key)
	require.Equal(t, map[string]any{"id": float64(42), "key": repo.key.Key, "group_id": float64(3)}, response.Data)
	request("42", valid, http.StatusConflict)
	require.Equal(t, 2, repo.writes)
}
