package bot

import (
	"crypto/rand"
	"fmt"
	"log"
	"math/big"
	"sync"
	"time"

	"ok-gobot/internal/config"
	"ok-gobot/internal/storage"
)

// AuthManager handles user authorization
type AuthManager struct {
	store           *storage.Store
	config          config.AuthConfig
	now             func() time.Time
	pairingCodes    map[string]*PairingCode
	pairingAttempts map[int64]*pairingAttempt
	pairRequests    map[int64]pairRequestWindow
	mu              sync.RWMutex
}

// PairingCode represents a temporary pairing code
type PairingCode struct {
	Code      string
	ExpiresAt time.Time
}

// pairingAttempt tracks brute-force attempts per user
type pairingAttempt struct {
	Count       int
	FirstFailed time.Time
	LockedAt    time.Time
}

const (
	maxPairingAttempts   = 5
	pairingAttemptWindow = 15 * time.Minute
	pairingLockout       = 15 * time.Minute
	maxPairRequests      = 5
	pairRequestPeriod    = time.Minute
)

type pairRequestWindow struct {
	count     int
	expiresAt time.Time
}

func (attempt *pairingAttempt) expiresAt() time.Time {
	if attempt.Count >= maxPairingAttempts {
		return attempt.LockedAt.Add(pairingLockout)
	}
	return attempt.FirstFailed.Add(pairingAttemptWindow)
}

// NewAuthManager creates a new authorization manager
func NewAuthManager(store *storage.Store, cfg config.AuthConfig) *AuthManager {
	am := newAuthManager(store, cfg, time.Now)
	go am.cleanupExpiredPairingState()
	return am
}

func newAuthManager(store *storage.Store, cfg config.AuthConfig, now func() time.Time) *AuthManager {
	return &AuthManager{
		store:           store,
		config:          cfg,
		now:             now,
		pairingCodes:    make(map[string]*PairingCode),
		pairingAttempts: make(map[int64]*pairingAttempt),
		pairRequests:    make(map[int64]pairRequestWindow),
	}
}

// CheckAccess checks if a user has access to the bot
func (am *AuthManager) CheckAccess(userID int64, chatID int64) bool {
	switch am.config.Mode {
	case "open":
		return am.config.AllowOpen

	case "allowlist", "pairing":
		if am.IsAdmin(userID) {
			return true
		}
		if am.config.Mode == "allowlist" {
			for _, allowedID := range am.config.AllowedUsers {
				if allowedID == userID {
					return true
				}
			}
		}
		return am.store.IsUserAuthorized(userID)

	default:
		log.Printf("[auth] unknown auth mode %q — denying access (fail-closed)", am.config.Mode)
		return false
	}
}

// CheckDirectMessageAccess checks DM access by sender ID only.
func (am *AuthManager) CheckDirectMessageAccess(userID int64) bool {
	return am.CheckAccess(userID, userID)
}

// IsAdmin checks if a user is the admin
func (am *AuthManager) IsAdmin(userID int64) bool {
	return am.config.AdminID != 0 && am.config.AdminID == userID
}

// GeneratePairingCode generates a new 6-digit pairing code
func (am *AuthManager) GeneratePairingCode() string {
	am.mu.Lock()
	defer am.mu.Unlock()

	// Generate random 6-digit code
	code := am.generateRandomCode()

	// Store with 5 minute expiry
	am.pairingCodes[code] = &PairingCode{
		Code:      code,
		ExpiresAt: am.now().Add(5 * time.Minute),
	}

	return code
}

func (am *AuthManager) allowPairRequest(userID int64) bool {
	am.mu.Lock()
	defer am.mu.Unlock()

	now := am.now()
	window := am.pairRequests[userID]
	if !now.Before(window.expiresAt) {
		window = pairRequestWindow{expiresAt: now.Add(pairRequestPeriod)}
	}
	if window.count >= maxPairRequests {
		return false
	}
	window.count++
	am.pairRequests[userID] = window
	return true
}

// ValidatePairingCode validates a pairing code and authorizes the user.
// Returns false and enforces lockout after maxPairingAttempts failed attempts.
func (am *AuthManager) ValidatePairingCode(code string, userID int64, username string) bool {
	am.mu.Lock()
	defer am.mu.Unlock()

	now := am.now()
	if attempt, ok := am.pairingAttempts[userID]; ok {
		if !now.Before(attempt.expiresAt()) {
			delete(am.pairingAttempts, userID)
		} else if attempt.Count >= maxPairingAttempts {
			return false
		}
	}

	pairingCode, exists := am.pairingCodes[code]
	if !exists {
		am.recordFailedAttempt(userID, now)
		return false
	}

	if !now.Before(pairingCode.ExpiresAt) {
		delete(am.pairingCodes, code)
		am.recordFailedAttempt(userID, now)
		return false
	}

	if err := am.store.AuthorizeUser(userID, username, "pairing_code"); err != nil {
		return false
	}

	delete(am.pairingCodes, code)
	delete(am.pairingAttempts, userID) // reset on success
	return true
}

// recordFailedAttempt increments the failed attempt counter for a user.
// Must be called with am.mu held.
func (am *AuthManager) recordFailedAttempt(userID int64, now time.Time) {
	attempt, ok := am.pairingAttempts[userID]
	if !ok {
		attempt = &pairingAttempt{FirstFailed: now}
		am.pairingAttempts[userID] = attempt
	}
	attempt.Count++
	if attempt.Count >= maxPairingAttempts {
		attempt.LockedAt = now
		log.Printf("[auth] user %d locked out from pairing after %d failed attempts", userID, attempt.Count)
	}
}

// AuthorizeUser manually authorizes a user (admin action)
func (am *AuthManager) AuthorizeUser(userID int64, username string) error {
	return am.store.AuthorizeUser(userID, username, "admin")
}

// DeauthorizeUser removes authorization from a user
func (am *AuthManager) DeauthorizeUser(userID int64) error {
	return am.store.DeauthorizeUser(userID)
}

// ListAuthorizedUsers returns all authorized users
func (am *AuthManager) ListAuthorizedUsers() ([]storage.AuthorizedUser, error) {
	return am.store.ListAuthorizedUsers()
}

// generateRandomCode generates a random 6-digit code
func (am *AuthManager) generateRandomCode() string {
	// Generate a random number between 100000 and 999999
	max := big.NewInt(900000)
	n, err := rand.Int(rand.Reader, max)
	if err != nil {
		// Fallback to timestamp-based code
		return fmt.Sprintf("%06d", time.Now().Unix()%1000000)
	}
	return fmt.Sprintf("%06d", n.Int64()+100000)
}

// cleanupExpiredPairingState periodically removes expired codes and rate-limit state.
func (am *AuthManager) cleanupExpiredPairingState() {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()

	for range ticker.C {
		am.mu.Lock()
		now := am.now()
		for code, pairingCode := range am.pairingCodes {
			if !now.Before(pairingCode.ExpiresAt) {
				delete(am.pairingCodes, code)
			}
		}
		for userID, attempt := range am.pairingAttempts {
			if !now.Before(attempt.expiresAt()) {
				delete(am.pairingAttempts, userID)
			}
		}
		for userID, window := range am.pairRequests {
			if !now.Before(window.expiresAt) {
				delete(am.pairRequests, userID)
			}
		}
		am.mu.Unlock()
	}
}
