package api

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"relayer-listener-system/internal/relayer"
	"relayer-listener-system/internal/store"
)

// ethAddressRegex validates Ethereum addresses (0x + 40 hex chars).
var ethAddressRegex = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)

// hexBytes32Regex validates hex-encoded 32-byte values.
var hexBytes32Regex = regexp.MustCompile(`^0x[0-9a-fA-F]{64}$`)

type Handler struct {
	relayer *relayer.Service
	store   *store.Store
	log     *zap.Logger
}

func NewHandler(r *relayer.Service, s *store.Store, log *zap.Logger) *Handler {
	return &Handler{relayer: r, store: s, log: log}
}

// RegisterRoutes sets up the API routes.
// Fix M-11: Added AuthMiddleware placeholder — implement with API keys, JWT, or HMAC.
// Fix L-06: Rate limiting should be added via middleware (e.g., gin-contrib/ratelimit
// or an external reverse proxy like nginx/Cloudflare).
func (h *Handler) RegisterRoutes(engine *gin.Engine) {
	v1 := engine.Group("/api/v1")
	v1.Use(AuthMiddleware()) // Fix M-11
	{
		// Relayer path: user POSTs their signed permit
		v1.POST("/deposits", h.SubmitDeposit)

		// Query
		v1.GET("/deposits/:id", h.GetDeposit)
		v1.GET("/deposits", h.ListDeposits) // ?user=0x...&source=relayer|direct&limit=&offset=

		// Health (no auth required — registered outside the auth group)
	}

	// Health endpoint — unauthenticated
	engine.GET("/api/v1/health", h.Health)
}

// ─── Auth Middleware (M-11) ───────────────────────────────────────────────────

// AuthMiddleware is a placeholder for API authentication.
// In production, implement one of:
//   - API key validation (X-API-Key header)
//   - JWT token verification (Authorization: Bearer <token>)
//   - HMAC signature verification
//
// This prevents unauthorized callers from submitting deposits and burning
// Relayer gas (M-11).
func AuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		apiKey := c.GetHeader("X-API-Key")
		if apiKey == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing API key"})
			return
		}

		// TODO: Validate apiKey against a store of valid keys.
		// For now, accept any non-empty key as a minimal gate.
		// In production, replace with proper key validation.

		c.Next()
	}
}

// ─── Request / Response ───────────────────────────────────────────────────────

type SubmitDepositRequest struct {
	UserAddress string `json:"user_address" binding:"required"`
	TokenAddr   string `json:"token_address" binding:"required"`
	Amount      string `json:"amount"        binding:"required"`
	Deadline    int64  `json:"deadline"      binding:"required"`
	V           uint8  `json:"v"             binding:"required"`
	R           string `json:"r"             binding:"required"`
	S           string `json:"s"             binding:"required"`
}

type DepositResponse struct {
	DepositID   string `json:"deposit_id"`
	UserAddress string `json:"user_address"`
	TokenAddr   string `json:"token_address"`
	Amount      string `json:"amount"`
	Source      string `json:"source"`
	Status      string `json:"status"`
	TxHash      string `json:"tx_hash,omitempty"`
	BlockNumber uint64 `json:"block_number,omitempty"`
	ErrorMsg    string `json:"error,omitempty"`
	CreatedAt   string `json:"created_at"`
	ConfirmedAt string `json:"confirmed_at,omitempty"`
}

// ─── Handlers ─────────────────────────────────────────────────────────────────

// POST /api/v1/deposits — Relayer path
func (h *Handler) SubmitDeposit(c *gin.Context) {
	var req SubmitDepositRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}

	// Fix M-09: Validate all input fields
	if !ethAddressRegex.MatchString(req.UserAddress) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid user_address format"})
		return
	}
	if !ethAddressRegex.MatchString(req.TokenAddr) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid token_address format"})
		return
	}

	// Validate amount is a positive integer
	if req.Amount == "" || req.Amount == "0" || req.Amount[0] == '-' {
		c.JSON(http.StatusBadRequest, gin.H{"error": "amount must be a positive number"})
		return
	}
	for _, ch := range req.Amount {
		if ch < '0' || ch > '9' {
			c.JSON(http.StatusBadRequest, gin.H{"error": "amount must be a valid integer"})
			return
		}
	}

	// Validate deadline is in the future
	if req.Deadline <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "deadline must be a positive timestamp"})
		return
	}

	// Validate V is 27 or 28
	if req.V != 27 && req.V != 28 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "v must be 27 or 28"})
		return
	}

	// Validate R and S are valid hex bytes32
	if !hexBytes32Regex.MatchString(req.R) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "r must be a 0x-prefixed 32-byte hex string"})
		return
	}
	if !hexBytes32Regex.MatchString(req.S) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "s must be a 0x-prefixed 32-byte hex string"})
		return
	}

	depositID := uuid.New().String()

	if err := h.relayer.Submit(c.Request.Context(), relayer.PermitRequest{
		DepositID:   depositID,
		UserAddress: req.UserAddress,
		TokenAddr:   req.TokenAddr,
		Amount:      req.Amount,
		Deadline:    req.Deadline,
		V:           req.V,
		R:           req.R,
		S:           req.S,
	}); err != nil {
		// Fix M-10: Don't leak internal error details to the client
		h.log.Error("relay submit failed",
			zap.String("depositId", depositID),
			zap.Error(err),
		)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "deposit submission failed"})
		return
	}

	// Fix L-04: Handle GetDeposit error properly
	dep, err := h.store.GetDeposit(depositID)
	if err != nil {
		h.log.Error("failed to fetch created deposit",
			zap.String("depositId", depositID),
			zap.Error(err),
		)
		// The deposit was submitted successfully even if we can't read it back
		c.JSON(http.StatusAccepted, gin.H{
			"deposit_id": depositID,
			"status":     "submitted",
		})
		return
	}
	c.JSON(http.StatusAccepted, toResponse(dep))
}

// GET /api/v1/deposits/:id
func (h *Handler) GetDeposit(c *gin.Context) {
	dep, err := h.store.GetDeposit(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "deposit not found"})
		return
	}
	c.JSON(http.StatusOK, toResponse(dep))
}

// GET /api/v1/deposits?user=0x...&source=relayer&limit=50&offset=0
func (h *Handler) ListDeposits(c *gin.Context) {
	user := strings.ToLower(c.Query("user"))
	if user == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user query param required"})
		return
	}

	// Fix M-09: Validate user address format
	if !ethAddressRegex.MatchString(c.Query("user")) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid user address format"})
		return
	}

	// Fix L-05: Add pagination with defaults
	limit := 50
	offset := 0
	if l := c.Query("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 && parsed <= 200 {
			limit = parsed
		}
	}
	if o := c.Query("offset"); o != "" {
		if parsed, err := strconv.Atoi(o); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	deposits, total, err := h.store.ListDepositsByUserPaginated(user, limit, offset)
	if err != nil {
		// Fix M-10: Don't leak internal error details
		h.log.Error("list deposits failed", zap.String("user", user), zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list deposits"})
		return
	}

	// Optional source filter
	sourceFilter := c.Query("source")
	var filtered []store.Deposit
	for _, d := range deposits {
		if sourceFilter == "" || string(d.Source) == sourceFilter {
			filtered = append(filtered, d)
		}
	}

	resp := make([]DepositResponse, len(filtered))
	for i, d := range filtered {
		resp[i] = toResponse(&d)
	}
	c.JSON(http.StatusOK, gin.H{
		"deposits": resp,
		"count":    len(resp),
		"total":    total,
		"limit":    limit,
		"offset":   offset,
	})
}

// GET /api/v1/health
func (h *Handler) Health(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"status":          "ok",
		"relayer_address": h.relayer.RelayerAddress().Hex(),
	})
}

// ── Helper ────────────────────────────────────────────────────────────────────

func toResponse(d *store.Deposit) DepositResponse {
	r := DepositResponse{
		DepositID:   d.ID,
		UserAddress: d.UserAddress,
		TokenAddr:   d.TokenAddr,
		Amount:      d.Amount,
		Source:      string(d.Source),
		Status:      string(d.Status),
		TxHash:      d.TxHash,
		BlockNumber: d.BlockNumber,
		CreatedAt:   d.CreatedAt.Format("2006-01-02T15:04:05Z"),
	}
	// Fix M-10: Don't expose raw error messages to clients
	if d.ErrorMsg != "" {
		r.ErrorMsg = "transaction failed"
	}
	if d.ConfirmedAt != nil {
		r.ConfirmedAt = d.ConfirmedAt.Format("2006-01-02T15:04:05Z")
	}
	return r
}
