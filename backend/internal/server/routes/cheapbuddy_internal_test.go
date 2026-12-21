package routes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type cheapBuddyPermissionKeyRepo struct {
	service.APIKeyRepository
	key   *service.APIKey
	err   error
	calls int
}

func (r *cheapBuddyPermissionKeyRepo) GetByKeyForAuth(_ context.Context, key string) (*service.APIKey, error) {
	r.calls++
	if r.err != nil {
		return nil, r.err
	}
	if r.key == nil || key != r.key.Key {
		return nil, service.ErrAPIKeyNotFound
	}
	clone := *r.key
	return &clone, nil
}

type cheapBuddyPermissionUserRepo struct {
	service.UserRepository
	user *service.User
	err  error
}

func (r *cheapBuddyPermissionUserRepo) GetByID(context.Context, int64) (*service.User, error) {
	return r.user, r.err
}

type cheapBuddyPermissionBillingRepo struct{ service.UsageBillingRepository }

type cheapBuddyPermissionSubscriptionRepo struct {
	service.UserSubscriptionRepository
	subscription *service.UserSubscription
	lookupErr    error
}

func (r *cheapBuddyPermissionSubscriptionRepo) GetActiveByUserIDAndGroupID(_ context.Context, userID, groupID int64) (*service.UserSubscription, error) {
	if r.lookupErr != nil {
		return nil, r.lookupErr
	}
	if r.subscription == nil || r.subscription.UserID != userID || r.subscription.GroupID != groupID {
		return nil, service.ErrSubscriptionNotFound
	}
	clone := *r.subscription
	return &clone, nil
}

func (r *cheapBuddyPermissionSubscriptionRepo) GetByID(_ context.Context, id int64) (*service.UserSubscription, error) {
	if r.subscription == nil || r.subscription.ID != id {
		return nil, service.ErrSubscriptionNotFound
	}
	clone := *r.subscription
	return &clone, nil
}

func (r *cheapBuddyPermissionSubscriptionRepo) ActivateWindows(_ context.Context, id int64, dailyStart, periodicStart time.Time) error {
	if r.subscription == nil || r.subscription.ID != id {
		return service.ErrSubscriptionNotFound
	}
	r.subscription.DailyWindowStart = &dailyStart
	r.subscription.WeeklyWindowStart = &periodicStart
	r.subscription.MonthlyWindowStart = &periodicStart
	return nil
}

func TestCheapBuddyMediaModelPermissions(t *testing.T) {
	t.Setenv("SUB2API_RELAY_SERVICE_TOKEN", "private-test-token")
	gin.SetMode(gin.TestMode)
	media := []string{"gpt-image-2.5", "gpt-image-2.6", "grok-imagine-image-2.0", "MiniMax-H3", "gemini-nano-banana-3"}
	promo := []string{"gpt-6-astra", "gpt-6.2-astra", "gpt-6.2-sol"}
	past := time.Now().Add(-time.Hour)
	future := time.Now().Add(time.Hour)
	validBody := func(models []string) string {
		body, err := json.Marshal(map[string]any{"api_key": "customer-key", "models": models})
		require.NoError(t, err)
		return string(body)
	}
	for _, tc := range []struct {
		name                        string
		auth                        string
		body                        string
		mutate                      func(*service.APIKey, *cheapBuddyPermissionUserRepo, *cheapBuddyPermissionKeyRepo)
		subscriptionStatus          string
		subscriptionExpiry          *time.Time
		subscriptionDailyUsage      float64
		subscriptionLookupErr       error
		subscriptionServiceMissing  bool
		subscriptionWindowsInactive bool
		groupDailyLimit             float64
		status                      int
		want                        []string
		noLookup                    bool
	}{
		{name: "shared permits all five media", body: validBody(media), status: 200, want: media},
		{name: "group2 permits all five media", body: validBody(media), mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.ID = 2
		}, status: 200, want: media},
		{name: "group3 permits all five media", body: validBody(media), mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.ID = 3
		}, status: 200, want: media},
		{name: "promo excludes media", body: validBody(media), mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.ID = 6
			k.Group.ModelAllowlist.Models = promo
		}, status: 200, want: []string{}},
		{name: "promo returns only requested GPT", body: validBody([]string{media[4], promo[1], "unlisted"}), mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.ModelAllowlist.Models = promo
		}, status: 200, want: []string{promo[1]}},
		{name: "active subscription permits media even when public groups are restricted", body: validBody(media), subscriptionStatus: service.SubscriptionStatusActive, status: 200, want: media, mutate: func(k *service.APIKey, u *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.SubscriptionType = service.SubscriptionTypeSubscription
			u.user.RestrictPublicGroups = true
		}},
		{name: "active subscription initializes usage windows before permitting", body: validBody(media), subscriptionStatus: service.SubscriptionStatusActive, subscriptionWindowsInactive: true, status: 200, want: media, mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.SubscriptionType = service.SubscriptionTypeSubscription
		}},
		{name: "subscription group without a bound subscription is denied", body: validBody(media), subscriptionLookupErr: service.ErrSubscriptionNotFound, status: 403, mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.SubscriptionType = service.SubscriptionTypeSubscription
		}},
		{name: "expired subscription is denied", body: validBody(media), subscriptionStatus: service.SubscriptionStatusExpired, status: 403, mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.SubscriptionType = service.SubscriptionTypeSubscription
		}},
		{name: "subscription past expiry is denied", body: validBody(media), subscriptionStatus: service.SubscriptionStatusActive, subscriptionExpiry: &past, status: 403, mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.SubscriptionType = service.SubscriptionTypeSubscription
		}},
		{name: "exhausted subscription quota is denied", body: validBody(media), subscriptionStatus: service.SubscriptionStatusActive, subscriptionDailyUsage: 1.01, groupDailyLimit: 1, status: 429, mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.SubscriptionType = service.SubscriptionTypeSubscription
		}},
		{name: "subscription lookup errors fail closed", body: validBody(media), subscriptionLookupErr: errors.New("subscription store unavailable"), status: 403, mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.SubscriptionType = service.SubscriptionTypeSubscription
		}},
		{name: "missing subscription service fails closed", body: validBody(media), subscriptionStatus: service.SubscriptionStatusActive, subscriptionServiceMissing: true, status: 403, mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.SubscriptionType = service.SubscriptionTypeSubscription
		}},
		{name: "disabled allowlist permits exact requested IDs", body: validBody([]string{"custom-media", "MiniMax-H3"}), mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.ModelAllowlist.Enabled = false
		}, status: 200, want: []string{"custom-media", "MiniMax-H3"}},
		{name: "empty enabled allowlist denies all", body: validBody(media), mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.ModelAllowlist.Models = nil
		}, status: 200, want: []string{}},
		{name: "missing service token", auth: "none", body: validBody(media), status: 401, noLookup: true},
		{name: "wrong same length service token", auth: "Bearer private-test-tokeX", body: validBody(media), status: 401, noLookup: true},
		{name: "missing bearer prefix", auth: "private-test-token", body: validBody(media), status: 401, noLookup: true},
		{name: "malformed JSON", body: "{", status: 400, noLookup: true},
		{name: "wrong token length", auth: "Bearer short", body: validBody(media), status: 401, noLookup: true},
		{name: "multiple JSON values", body: validBody(media) + `{}`, status: 400, noLookup: true},
		{name: "wrong models type", body: `{"api_key":"customer-key","models":"x"}`, status: 400, noLookup: true},
		{name: "deleted group", body: validBody(media), mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.Status = "deleted"
		}, status: 403},
		{name: "nonpositive group ID", body: validBody(media), mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.ID = 0
		}, status: 403},
		{name: "revoked exclusive group access", body: validBody(media), mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.IsExclusive = true
		}, status: 403},
		{name: "restricted public group access", body: validBody(media), mutate: func(_ *service.APIKey, u *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			u.user.RestrictPublicGroups = true
		}, status: 403},
		{name: "permitted exclusive group", body: validBody(media), mutate: func(k *service.APIKey, u *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.IsExclusive = true
			u.user.AllowedGroups = []int64{k.Group.ID}
		}, status: 200, want: media},
		{name: "missing key", body: `{"models":["x"]}`, status: 400, noLookup: true},
		{name: "blank key", body: `{"api_key":"  ","models":["x"]}`, status: 400, noLookup: true},
		{name: "missing models", body: `{"api_key":"customer-key"}`, status: 400, noLookup: true},
		{name: "empty models", body: validBody([]string{}), status: 400, noLookup: true},
		{name: "empty model ID", body: validBody([]string{""}), status: 400, noLookup: true},
		{name: "padded model ID", body: validBody([]string{" MiniMax-H3 "}), status: 400, noLookup: true},
		{name: "model ID too long", body: validBody([]string{strings.Repeat("a", 201)}), status: 400, noLookup: true},
		{name: "too many models", body: validBody(strings.Split(strings.Repeat("x,", 32)+"x", ",")), status: 400, noLookup: true},
		{name: "body over 4KiB", body: validBody(media) + strings.Repeat(" ", 4096), status: 400, noLookup: true},
		{name: "max model ID and count", body: validBody(append([]string{strings.Repeat("a", 200)}, strings.Split(strings.Repeat("x,", 30)+"x", ",")...)), mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.ModelAllowlist.Enabled = false
		}, status: 200, want: append([]string{strings.Repeat("a", 200)}, strings.Split(strings.Repeat("x,", 30)+"x", ",")...)},
		{name: "invalid customer key", body: `{"api_key":"invalid-key","models":["x"]}`, status: 401},
		{name: "key lookup failure", body: validBody(media), mutate: func(_ *service.APIKey, _ *cheapBuddyPermissionUserRepo, r *cheapBuddyPermissionKeyRepo) {
			r.err = errors.New("lookup failed")
		}, status: 401},
		{name: "disabled key", body: validBody(media), mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Status = service.StatusAPIKeyDisabled
		}, status: 401},
		{name: "disabled user", body: validBody(media), mutate: func(_ *service.APIKey, u *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			u.user.Status = "disabled"
		}, status: 401},
		{name: "user lookup failure", body: validBody(media), mutate: func(_ *service.APIKey, u *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			u.err = errors.New("lookup failed")
		}, status: 401},
		{name: "user mismatch", body: validBody(media), mutate: func(_ *service.APIKey, u *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			clone := *u.user
			clone.ID = 9
			u.user = &clone
		}, status: 401},
		{name: "expired active key", body: validBody(media), mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.ExpiresAt = &past
		}, status: 403},
		{name: "exhausted active key", body: validBody(media), mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Quota = 1
			k.QuotaUsed = 1
		}, status: 403},
		{name: "missing group", body: validBody(media), mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group = nil
		}, status: 403},
		{name: "unbound group", body: validBody(media), mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.GroupID = nil
		}, status: 403},
		{name: "group mismatch", body: validBody(media), mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			id := int64(99)
			k.GroupID = &id
		}, status: 403},
		{name: "inactive group", body: validBody(media), mutate: func(k *service.APIKey, _ *cheapBuddyPermissionUserRepo, _ *cheapBuddyPermissionKeyRepo) {
			k.Group.Status = "disabled"
		}, status: 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := &service.Group{ID: 4, Status: service.StatusActive, Hydrated: true, ModelAllowlist: service.GroupModelAllowlist{Enabled: true, Models: media}}
			if tc.groupDailyLimit > 0 {
				group.DailyLimitUSD = &tc.groupDailyLimit
			}
			user := &service.User{ID: 7, Status: service.StatusActive}
			key := &service.APIKey{ID: 10, Key: "customer-key", UserID: user.ID, User: user, Status: service.StatusActive, GroupID: &group.ID, Group: group}
			keyRepo := &cheapBuddyPermissionKeyRepo{key: key}
			userRepo := &cheapBuddyPermissionUserRepo{user: user}
			if tc.mutate != nil {
				tc.mutate(key, userRepo, keyRepo)
			}
			apiKeyService := service.NewAPIKeyService(keyRepo, userRepo, nil, nil, nil, nil, nil)
			var subscriptionService *service.SubscriptionService
			if !tc.subscriptionServiceMissing {
				if group.IsSubscriptionType() {
					status := tc.subscriptionStatus
					if status == "" {
						status = service.SubscriptionStatusActive
					}
					expiresAt := future
					if tc.subscriptionExpiry != nil {
						expiresAt = *tc.subscriptionExpiry
					}
					subscription := &service.UserSubscription{
						ID: 20, UserID: user.ID, GroupID: group.ID, Status: status,
						StartsAt: time.Now().Add(-time.Hour), ExpiresAt: expiresAt,
						DailyUsageUSD: tc.subscriptionDailyUsage,
					}
					if !tc.subscriptionWindowsInactive {
						now := time.Now()
						subscription.DailyWindowStart = &now
						subscription.WeeklyWindowStart = &now
						subscription.MonthlyWindowStart = &now
					}
					subscriptionRepo := &cheapBuddyPermissionSubscriptionRepo{subscription: subscription, lookupErr: tc.subscriptionLookupErr}
					subscriptionService = service.NewSubscriptionService(nil, subscriptionRepo, nil, nil, nil)
					t.Cleanup(subscriptionService.Stop)
				}
			}
			router := gin.New()
			RegisterCheapBuddyInternalRoutes(router, apiKeyService, &cheapBuddyPermissionBillingRepo{}, subscriptionService)
			req := httptest.NewRequest(http.MethodPost, "/api/internal/cheapbuddy/media-model-permissions", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			auth := tc.auth
			if auth == "" {
				auth = "Bearer private-test-token"
			}
			if auth != "none" {
				req.Header.Set("Authorization", auth)
			}
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, req)
			require.Equal(t, tc.status, recorder.Code, recorder.Body.String())
			if tc.noLookup {
				require.Zero(t, keyRepo.calls)
			}
			if tc.status == http.StatusOK {
				var response struct {
					Models []string `json:"models"`
				}
				require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
				require.Equal(t, tc.want, response.Models)
			} else {
				require.Empty(t, recorder.Body.String())
			}
		})
	}
}

func TestConstantTimeBearerMatch(t *testing.T) {
	t.Parallel()

	const token = "test-token-value"
	for _, testCase := range []struct {
		name          string
		authorization string
		want          bool
	}{
		{name: "valid", authorization: "Bearer " + token, want: true},
		{name: "missing prefix", authorization: token, want: false},
		{name: "wrong token", authorization: "Bearer test-token-valuX", want: false},
		{name: "wrong length", authorization: "Bearer short", want: false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			if got := constantTimeBearerMatch(testCase.authorization, token); got != testCase.want {
				t.Fatalf("constantTimeBearerMatch() = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestCheapBuddyBillingHelpers(t *testing.T) {
	t.Parallel()

	if got := quotaToUSD(1000000, cheapBuddyDefaultQuotaPerUSD); got != 2 {
		t.Fatalf("quotaToUSD() = %v, want 2", got)
	}
	if got := cheapBuddyBillingRequestID(cheapBuddyBillingOperationCapture, "req-1"); got != "batch_image_capture:req-1" {
		t.Fatalf("capture request id = %q", got)
	}
	if !(&cheapBuddyBillingRequest{RequestID: "req-1", APIKeyID: 1, UserID: 2, Amount: 100}).valid(cheapBuddyBillingOperationReserve) {
		t.Fatal("reserve request should be valid")
	}
	if (&cheapBuddyBillingRequest{RequestID: "req-1", APIKeyID: 1, UserID: 2, HeldAmount: 100, ActualAmount: 101}).valid(cheapBuddyBillingOperationCapture) {
		t.Fatal("capture request exceeding hold should be invalid")
	}
}
