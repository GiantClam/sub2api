package routes

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

const (
	cheapBuddyInternalPath         = "/api/internal/cheapbuddy/identity"
	cheapBuddyMediaPermissionsPath = "/api/internal/cheapbuddy/media-model-permissions"
	cheapBuddyBillingReservePath   = "/api/internal/cheapbuddy/billing/reserve"
	cheapBuddyBillingCapturePath   = "/api/internal/cheapbuddy/billing/capture"
	cheapBuddyBillingReleasePath   = "/api/internal/cheapbuddy/billing/release"
	cheapBuddyMaxBodyBytes         = 4 << 10
	cheapBuddyDefaultQuotaPerUSD   = 500000.0
)

// RegisterCheapBuddyInternalRoutes exposes the private identity and billing
// bridge used by CheapBuddy Relay. The billing repository supplies the same
// transactional, idempotent balance hold semantics used by native Sub2API
// batch-image billing.
func RegisterCheapBuddyInternalRoutes(
	r gin.IRoutes,
	apiKeyService *service.APIKeyService,
	billingRepository service.UsageBillingRepository,
	subscriptionService *service.SubscriptionService,
) {
	serviceToken := strings.TrimSpace(os.Getenv("SUB2API_RELAY_SERVICE_TOKEN"))
	if serviceToken == "" || apiKeyService == nil || billingRepository == nil {
		return
	}
	quotaPerUSD := configuredCheapBuddyQuotaPerUSD()

	r.POST(cheapBuddyInternalPath, func(c *gin.Context) {
		if !constantTimeBearerMatch(c.GetHeader("Authorization"), serviceToken) {
			c.Status(http.StatusUnauthorized)
			return
		}

		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, cheapBuddyMaxBodyBytes)
		var request struct {
			APIKey string `json:"api_key"`
		}
		if err := c.ShouldBindJSON(&request); err != nil || strings.TrimSpace(request.APIKey) == "" {
			c.Status(http.StatusBadRequest)
			return
		}

		apiKey, user, err := apiKeyService.ValidateKey(c.Request.Context(), strings.TrimSpace(request.APIKey))
		if err != nil || apiKey == nil || user == nil || apiKey.ID <= 0 || user.ID <= 0 || apiKey.UserID != user.ID {
			// Do not disclose whether a credential exists to the caller; Relay
			// maps this response to its normal API authentication failure.
			c.Status(http.StatusUnauthorized)
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"user_id":    user.ID,
			"api_key_id": apiKey.ID,
		})
	})

	registerCheapBuddyMediaPermissionsRoute(r, serviceToken, apiKeyService, subscriptionService)

	registerCheapBuddyBillingRoute(r, cheapBuddyBillingReservePath, serviceToken, billingRepository, quotaPerUSD, cheapBuddyBillingOperationReserve)
	registerCheapBuddyBillingRoute(r, cheapBuddyBillingCapturePath, serviceToken, billingRepository, quotaPerUSD, cheapBuddyBillingOperationCapture)
	registerCheapBuddyBillingRoute(r, cheapBuddyBillingReleasePath, serviceToken, billingRepository, quotaPerUSD, cheapBuddyBillingOperationRelease)
}

func registerCheapBuddyMediaPermissionsRoute(
	r gin.IRoutes,
	serviceToken string,
	apiKeyService *service.APIKeyService,
	subscriptionService *service.SubscriptionService,
) {
	r.POST(cheapBuddyMediaPermissionsPath, func(c *gin.Context) {
		if !constantTimeBearerMatch(c.GetHeader("Authorization"), serviceToken) {
			c.Status(http.StatusUnauthorized)
			return
		}

		body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, cheapBuddyMaxBodyBytes))
		var request struct {
			APIKey string   `json:"api_key"`
			Models []string `json:"models"`
		}
		if err != nil || json.Unmarshal(body, &request) != nil || strings.TrimSpace(request.APIKey) == "" || len(request.Models) == 0 || len(request.Models) > 32 {
			c.Status(http.StatusBadRequest)
			return
		}
		for _, model := range request.Models {
			if model == "" || len(model) > 200 || strings.TrimSpace(model) != model {
				c.Status(http.StatusBadRequest)
				return
			}
		}

		apiKey, user, err := apiKeyService.ValidateKey(c.Request.Context(), strings.TrimSpace(request.APIKey))
		if err != nil || apiKey == nil || user == nil || apiKey.ID <= 0 || user.ID <= 0 || apiKey.UserID != user.ID {
			c.Status(http.StatusUnauthorized)
			return
		}
		group := apiKey.Group
		// A missing group is ambiguous: Relay must not interpret it as an
		// unrestricted allowlist. Match gateway key expiry and group semantics.
		if apiKey.IsExpired() || apiKey.IsQuotaExhausted() || apiKey.GroupID == nil || group == nil || group.ID <= 0 || *apiKey.GroupID != group.ID || !group.IsActive() {
			c.Status(http.StatusForbidden)
			return
		}
		if !group.IsSubscriptionType() && !user.CanBindGroup(group.ID, group.IsExclusive) {
			c.Status(http.StatusForbidden)
			return
		}
		if group.IsSubscriptionType() {
			if subscriptionService == nil {
				c.Status(http.StatusForbidden)
				return
			}
			subscription, err := subscriptionService.GetActiveSubscription(c.Request.Context(), user.ID, group.ID)
			if err != nil || subscription == nil {
				c.Status(http.StatusForbidden)
				return
			}
			needsMaintenance, validateErr := subscriptionService.ValidateAndCheckLimits(subscription, group)
			if needsMaintenance {
				refreshed, maintenanceErr := subscriptionService.EnsureWindowMaintenance(c.Request.Context(), subscription)
				if maintenanceErr != nil || refreshed == nil {
					c.Status(http.StatusInternalServerError)
					return
				}
				subscription = refreshed
				_, validateErr = subscriptionService.ValidateAndCheckLimits(subscription, group)
			}
			if validateErr != nil {
				status := http.StatusForbidden
				if errors.Is(validateErr, service.ErrDailyLimitExceeded) ||
					errors.Is(validateErr, service.ErrWeeklyLimitExceeded) ||
					errors.Is(validateErr, service.ErrMonthlyLimitExceeded) {
					status = http.StatusTooManyRequests
				}
				c.Status(status)
				return
			}
		}

		// Evaluate group rights directly: the public text catalog also intersects
		// provider mappings and therefore cannot authorize Relay-only media.
		allowed := make([]string, 0, len(request.Models))
		for _, model := range request.Models {
			if group.ModelAllowlist.Allows(model) {
				allowed = append(allowed, model)
			}
		}
		c.JSON(http.StatusOK, gin.H{"models": allowed})
	})
}

type cheapBuddyBillingOperation string

const (
	cheapBuddyBillingOperationReserve cheapBuddyBillingOperation = "reserve"
	cheapBuddyBillingOperationCapture cheapBuddyBillingOperation = "capture"
	cheapBuddyBillingOperationRelease cheapBuddyBillingOperation = "release"
)

type cheapBuddyBillingRequest struct {
	RequestID    string `json:"request_id"`
	APIKeyID     int64  `json:"api_key_id"`
	UserID       int64  `json:"user_id"`
	Amount       int64  `json:"amount"`
	HeldAmount   int64  `json:"held_amount"`
	ActualAmount int64  `json:"actual_amount"`
	PayloadHash  string `json:"payload_hash"`
}

func registerCheapBuddyBillingRoute(
	r gin.IRoutes,
	path string,
	serviceToken string,
	billingRepository service.UsageBillingRepository,
	quotaPerUSD float64,
	operation cheapBuddyBillingOperation,
) {
	r.POST(path, func(c *gin.Context) {
		if !constantTimeBearerMatch(c.GetHeader("Authorization"), serviceToken) {
			c.Status(http.StatusUnauthorized)
			return
		}

		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, cheapBuddyMaxBodyBytes)
		var request cheapBuddyBillingRequest
		if err := c.ShouldBindJSON(&request); err != nil || !request.valid(operation) {
			c.Status(http.StatusBadRequest)
			return
		}

		batchID := strings.TrimSpace(request.RequestID)
		holdAmount := request.Amount
		actualAmount := int64(0)
		switch operation {
		case cheapBuddyBillingOperationCapture:
			holdAmount = request.HeldAmount
			actualAmount = request.ActualAmount
		}

		command := &service.BatchImageBalanceHoldCommand{
			RequestID:          cheapBuddyBillingRequestID(operation, batchID),
			APIKeyID:           request.APIKeyID,
			UserID:             request.UserID,
			BatchID:            batchID,
			HoldAmount:         quotaToUSD(float64(holdAmount), quotaPerUSD),
			ActualAmount:       quotaToUSD(float64(actualAmount), quotaPerUSD),
			RequestPayloadHash: strings.TrimSpace(request.PayloadHash),
		}

		var err error
		switch operation {
		case cheapBuddyBillingOperationReserve:
			_, err = billingRepository.ReserveBatchImageBalance(c.Request.Context(), command)
		case cheapBuddyBillingOperationCapture:
			_, err = billingRepository.CaptureBatchImageBalance(c.Request.Context(), command)
		case cheapBuddyBillingOperationRelease:
			_, err = billingRepository.ReleaseBatchImageBalance(c.Request.Context(), command)
		}
		if err != nil {
			writeCheapBuddyBillingError(c, err)
			return
		}

		c.JSON(http.StatusOK, gin.H{"billing_request_id": command.RequestID})
	})
}

func (r cheapBuddyBillingRequest) valid(operation cheapBuddyBillingOperation) bool {
	if strings.TrimSpace(r.RequestID) == "" || r.APIKeyID <= 0 || r.UserID <= 0 {
		return false
	}
	switch operation {
	case cheapBuddyBillingOperationReserve, cheapBuddyBillingOperationRelease:
		return r.Amount > 0
	case cheapBuddyBillingOperationCapture:
		return r.HeldAmount > 0 && r.ActualAmount >= 0 && r.ActualAmount <= r.HeldAmount
	default:
		return false
	}
}

func cheapBuddyBillingRequestID(operation cheapBuddyBillingOperation, batchID string) string {
	switch operation {
	case cheapBuddyBillingOperationReserve:
		return service.BatchImageHoldRequestID(batchID)
	case cheapBuddyBillingOperationCapture:
		return service.BatchImageCaptureRequestID(batchID)
	case cheapBuddyBillingOperationRelease:
		return service.BatchImageReleaseRequestID(batchID)
	default:
		return ""
	}
}

func configuredCheapBuddyQuotaPerUSD() float64 {
	value, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv("SUB2API_RELAY_QUOTA_PER_USD")), 64)
	if err == nil && value > 0 && !math.IsNaN(value) && !math.IsInf(value, 0) {
		return value
	}
	return cheapBuddyDefaultQuotaPerUSD
}

func quotaToUSD(quota, quotaPerUSD float64) float64 {
	if quota <= 0 {
		return 0
	}
	return quota / quotaPerUSD
}

func writeCheapBuddyBillingError(c *gin.Context, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, service.ErrBatchImageInsufficientBalance):
		status = http.StatusPaymentRequired
	case errors.Is(err, service.ErrUsageBillingRequestConflict), errors.Is(err, service.ErrBatchImageSettlementCostExceedsHold):
		status = http.StatusConflict
	case errors.Is(err, service.ErrUserNotFound), errors.Is(err, service.ErrAPIKeyNotFound):
		status = http.StatusUnauthorized
	}
	c.Status(status)
}

func constantTimeBearerMatch(authorization, expectedToken string) bool {
	const prefix = "Bearer "
	if !strings.HasPrefix(authorization, prefix) {
		return false
	}
	providedToken := strings.TrimSpace(strings.TrimPrefix(authorization, prefix))
	if len(providedToken) != len(expectedToken) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(providedToken), []byte(expectedToken)) == 1
}
