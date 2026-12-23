package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/gin-gonic/gin"
)

type openAILegacySessionHashContextKey struct{}

var openAILegacySessionHashKey = openAILegacySessionHashContextKey{}

var (
	openAIStickyLegacyReadFallbackTotal atomic.Int64
	openAIStickyLegacyReadFallbackHit   atomic.Int64
	openAIStickyLegacyDualWriteTotal    atomic.Int64
)

func openAIStickyCompatStats() (legacyReadFallbackTotal, legacyReadFallbackHit, legacyDualWriteTotal int64) {
	return openAIStickyLegacyReadFallbackTotal.Load(),
		openAIStickyLegacyReadFallbackHit.Load(),
		openAIStickyLegacyDualWriteTotal.Load()
}

// DeriveSessionHashFromSeed computes the current-format sticky-session hash
// from an arbitrary seed string.
func DeriveSessionHashFromSeed(seed string) string {
	currentHash, _ := deriveOpenAISessionHashes(seed)
	return currentHash
}

func deriveOpenAISessionHashes(sessionID string) (currentHash string, legacyHash string) {
	normalized := strings.TrimSpace(sessionID)
	if normalized == "" {
		return "", ""
	}

	currentHash = fmt.Sprintf("%016x", xxhash.Sum64String(normalized))
	sum := sha256.Sum256([]byte(normalized))
	legacyHash = hex.EncodeToString(sum[:])
	return currentHash, legacyHash
}

func withOpenAILegacySessionHash(ctx context.Context, legacyHash string) context.Context {
	if ctx == nil {
		return nil
	}
	trimmed := strings.TrimSpace(legacyHash)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, openAILegacySessionHashKey, trimmed)
}

func openAILegacySessionHashFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	value, _ := ctx.Value(openAILegacySessionHashKey).(string)
	return strings.TrimSpace(value)
}

func attachOpenAILegacySessionHashToGin(c *gin.Context, legacyHash string) {
	if c == nil || c.Request == nil {
		return
	}
	c.Request = c.Request.WithContext(withOpenAILegacySessionHash(c.Request.Context(), legacyHash))
}

func (s *OpenAIGatewayService) openAISessionHashReadOldFallbackEnabled() bool {
	if s == nil || s.cfg == nil {
		return true
	}
	return s.cfg.Gateway.OpenAIWS.SessionHashReadOldFallback
}

func (s *OpenAIGatewayService) openAISessionHashDualWriteOldEnabled() bool {
	if s == nil || s.cfg == nil {
		return true
	}
	return s.cfg.Gateway.OpenAIWS.SessionHashDualWriteOld
}

func (s *OpenAIGatewayService) openAISessionCacheKey(sessionHash string) string {
	normalized := strings.TrimSpace(sessionHash)
	if normalized == "" {
		return ""
	}
	return "openai:" + normalized
}

func (s *OpenAIGatewayService) openAILegacySessionCacheKey(ctx context.Context, sessionHash string) string {
	legacyHash := openAILegacySessionHashFromContext(ctx)
	if legacyHash == "" {
		return ""
	}
	legacyKey := "openai:" + legacyHash
	if legacyKey == s.openAISessionCacheKey(sessionHash) {
		return ""
	}
	return legacyKey
}

func (s *OpenAIGatewayService) openAIStickyLegacyTTL(ttl time.Duration) time.Duration {
	legacyTTL := ttl
	if legacyTTL <= 0 {
		legacyTTL = openaiStickySessionTTL
	}
	if legacyTTL > 10*time.Minute {
		return 10 * time.Minute
	}
	return legacyTTL
}

func (s *OpenAIGatewayService) getStickySessionAccountID(ctx context.Context, groupID *int64, sessionHash string) (int64, error) {
	if s == nil || (s.cfg != nil && !s.cfg.Tuning().Sticky) || s.cache == nil {
		return 0, nil
	}

	primaryKey := s.openAISessionCacheKey(sessionHash)
	if primaryKey == "" {
		return 0, nil
	}

	accountID, err := s.cache.GetSessionAccountID(ctx, derefGroupID(groupID), primaryKey)
	if err == nil && accountID > 0 {
		return accountID, nil
	}
	if !s.openAISessionHashReadOldFallbackEnabled() {
		return accountID, err
	}

	legacyKey := s.openAILegacySessionCacheKey(ctx, sessionHash)
	if legacyKey == "" {
		return accountID, err
	}

	openAIStickyLegacyReadFallbackTotal.Add(1)
	legacyAccountID, legacyErr := s.cache.GetSessionAccountID(ctx, derefGroupID(groupID), legacyKey)
	if legacyErr == nil && legacyAccountID > 0 {
		openAIStickyLegacyReadFallbackHit.Add(1)
		return legacyAccountID, nil
	}
	return accountID, err
}

type OpenAIStickyOperation string

const (
	OpenAIStickySet     OpenAIStickyOperation = "set"
	OpenAIStickyBind    OpenAIStickyOperation = "bind"
	OpenAIStickyRefresh OpenAIStickyOperation = "refresh"
	OpenAIStickyDelete  OpenAIStickyOperation = "delete"
)

type OpenAIStickyUpdate struct {
	Operation               OpenAIStickyOperation
	ReplaceableAccountID    int64
	GroupID, AccountID      int64
	Primary, Legacy         string
	ReadLegacy, WriteLegacy bool
	TTL, LegacyTTL          time.Duration
}

type openAIStickyAtomicCache interface {
	UpdateOpenAISticky(ctx context.Context, update OpenAIStickyUpdate) (bool, error)
}

func (s *OpenAIGatewayService) updateSticky(ctx context.Context, groupID *int64, hash string, accountID int64, ttl time.Duration, op OpenAIStickyOperation, replaceableID int64) (handled bool, err error) {
	cache, ok := s.cache.(openAIStickyAtomicCache)
	if !ok {
		return false, nil
	}
	u := OpenAIStickyUpdate{
		ReplaceableAccountID: replaceableID, Operation: op, GroupID: derefGroupID(groupID), AccountID: accountID,
		Primary: s.openAISessionCacheKey(hash), Legacy: s.openAILegacySessionCacheKey(ctx, hash),
		ReadLegacy: s.openAISessionHashReadOldFallbackEnabled(), WriteLegacy: s.openAISessionHashDualWriteOldEnabled(),
		TTL: ttl, LegacyTTL: s.openAIStickyLegacyTTL(ttl),
	}
	applied, err := cache.UpdateOpenAISticky(ctx, u)
	if applied && u.Legacy != "" && u.WriteLegacy && (op == OpenAIStickySet || op == OpenAIStickyBind) {
		openAIStickyLegacyDualWriteTotal.Add(1)
	}
	return true, err
}

func (s *OpenAIGatewayService) setStickySessionAccountID(ctx context.Context, groupID *int64, sessionHash string, accountID int64, ttl time.Duration) error {
	if s == nil || (s.cfg != nil && !s.cfg.Tuning().Sticky) || s.cache == nil || accountID <= 0 {
		return nil
	}
	primaryKey := s.openAISessionCacheKey(sessionHash)
	if primaryKey == "" {
		return nil
	}

	if handled, err := s.updateSticky(ctx, groupID, sessionHash, accountID, ttl, OpenAIStickySet, 0); handled {
		return err
	}
	if err := s.cache.SetSessionAccountID(ctx, derefGroupID(groupID), primaryKey, accountID, ttl); err != nil {
		return err
	}

	if !s.openAISessionHashDualWriteOldEnabled() {
		return nil
	}
	legacyKey := s.openAILegacySessionCacheKey(ctx, sessionHash)
	if legacyKey == "" {
		return nil
	}
	if err := s.cache.SetSessionAccountID(ctx, derefGroupID(groupID), legacyKey, accountID, s.openAIStickyLegacyTTL(ttl)); err != nil {
		return err
	}
	openAIStickyLegacyDualWriteTotal.Add(1)
	return nil
}

// Selections can finish out of order. Only the winner may populate the
// migration key. Explicit BindStickySession calls retain force-bind semantics.
func (s *OpenAIGatewayService) bindOpenAIStickyIfAvailable(ctx context.Context, groupID *int64, sessionHash string, accountID, replaceableID int64) error {
	if s == nil || (s.cfg != nil && !s.cfg.Tuning().Sticky) || s.cache == nil || accountID <= 0 || strings.TrimSpace(sessionHash) == "" {
		return nil
	}
	ttl := s.openAIWSSessionStickyTTL()
	if handled, err := s.updateSticky(ctx, groupID, sessionHash, accountID, ttl, OpenAIStickyBind, replaceableID); handled {
		return err
	}
	cache, atomicBind := s.cache.(GatewayStickySessionCompareCache)
	// Preserve eager binding for adapters without conditional writes. The
	// production Redis adapter always supports atomic binding.
	if !atomicBind && !gatewayProfitControlGateActive(ctx) {
		return s.setStickySessionAccountID(ctx, groupID, sessionHash, accountID, ttl)
	}
	// The legacy fallback can own a session before its primary key exists.
	legacy := s.openAILegacySessionCacheKey(ctx, sessionHash)
	if !atomicBind || (legacy != "" && s.openAISessionHashReadOldFallbackEnabled()) {
		current, err := s.getStickySessionAccountID(ctx, groupID, sessionHash)
		if err != nil && !errors.Is(err, ErrStickySessionNotFound) {
			return err
		}
		if current > 0 && current != accountID && current != replaceableID {
			return nil
		}
	}
	if !atomicBind {
		return s.setStickySessionAccountID(ctx, groupID, sessionHash, accountID, ttl)
	}
	gid := derefGroupID(groupID)
	var replaceable []int64
	if replaceableID > 0 {
		replaceable = []int64{replaceableID}
	}
	bound, err := cache.CompareAndBindSessionAccountID(ctx, gid, s.openAISessionCacheKey(sessionHash), accountID, replaceable, ttl)
	if err != nil || !bound || legacy == "" || !s.openAISessionHashDualWriteOldEnabled() {
		return err
	}
	written, err := cache.CompareAndBindSessionAccountID(ctx, gid, legacy, accountID, replaceable, s.openAIStickyLegacyTTL(ttl))
	if written {
		openAIStickyLegacyDualWriteTotal.Add(1)
	}
	return err
}

func (s *OpenAIGatewayService) refreshStickySessionTTL(ctx context.Context, groupID *int64, sessionHash string, accountID int64, ttl time.Duration) error {
	if s == nil || (s.cfg != nil && !s.cfg.Tuning().Sticky) || s.cache == nil {
		return nil
	}
	primaryKey := s.openAISessionCacheKey(sessionHash)
	if primaryKey == "" {
		return nil
	}

	if handled, err := s.updateSticky(ctx, groupID, sessionHash, accountID, ttl, OpenAIStickyRefresh, 0); handled {
		return err
	}
	err := s.cache.RefreshSessionTTL(ctx, derefGroupID(groupID), primaryKey, ttl)
	if !s.openAISessionHashReadOldFallbackEnabled() && !s.openAISessionHashDualWriteOldEnabled() {
		return err
	}

	legacyKey := s.openAILegacySessionCacheKey(ctx, sessionHash)
	if legacyKey != "" {
		_ = s.cache.RefreshSessionTTL(ctx, derefGroupID(groupID), legacyKey, s.openAIStickyLegacyTTL(ttl))
	}
	return err
}

type openAIStickyCompareDeleteCache interface {
	DeleteSessionAccountIDIfBound(context.Context, int64, string, int64) error
}

// ReleaseOpenAIFailedBinding allows a replacement after a genuine account
// failure. Incompatible requests and temporary spillovers keep their owner.
func (s *OpenAIGatewayService) ReleaseOpenAIFailedBinding(ctx context.Context, groupID *int64, sessionHash string, accountID int64, failure *UpstreamFailoverError) {
	if sessionHash == "" || failure == nil || skipOpenAIHealthFailure(failure) || preserveOpenAIGuardianParentBinding(ctx, sessionHash) {
		return
	}
	if failure.Scope == GatewayFailureScopeAccount || failure.StatusCode == http.StatusUnauthorized ||
		failure.StatusCode == http.StatusTooManyRequests || failure.StatusCode >= http.StatusInternalServerError {
		_ = s.deleteOpenAIStickyIfBound(ctx, groupID, sessionHash, accountID)
	}
}

func (s *OpenAIGatewayService) deleteOpenAIStickyIfBound(ctx context.Context, groupID *int64, sessionHash string, accountID int64) error {
	if s == nil || s.cache == nil {
		return nil
	}
	primaryKey := s.openAISessionCacheKey(sessionHash)
	if primaryKey == "" {
		return nil
	}

	if handled, err := s.updateSticky(ctx, groupID, sessionHash, accountID, 0, OpenAIStickyDelete, 0); handled {
		return err
	}
	gid := derefGroupID(groupID)
	remove := func(key string) error {
		if cache, ok := s.cache.(openAIStickyCompareDeleteCache); ok {
			return cache.DeleteSessionAccountIDIfBound(ctx, gid, key, accountID)
		}
		current, err := s.cache.GetSessionAccountID(ctx, gid, key)
		if err != nil || current != accountID {
			return err
		}
		return s.cache.DeleteSessionAccountID(ctx, gid, key)
	}
	err := remove(primaryKey)
	if !s.openAISessionHashReadOldFallbackEnabled() && !s.openAISessionHashDualWriteOldEnabled() {
		return err
	}

	legacyKey := s.openAILegacySessionCacheKey(ctx, sessionHash)
	if legacyKey != "" {
		_ = remove(legacyKey)
	}
	return err
}
