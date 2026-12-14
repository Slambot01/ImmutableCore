package services

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"time"

	apperrors "finance-dashboard/errors"
	"finance-dashboard/models"
	"finance-dashboard/utils"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// TokenService manages the full token lifecycle: issuance of short-lived
// access tokens paired with long-lived refresh tokens, automatic rotation
// on refresh, and family-based revocation for replay attack detection.
type TokenService struct {
	DB                     *gorm.DB
	JWTSecret              string
	AccessTokenExpiryMins  int
	RefreshTokenExpiryDays int
}

// refreshGracePeriod: a token replaced this recently is most likely a parallel
// refresh from the same client (two tabs), not a stolen copy.
const refreshGracePeriod = 10 * time.Second

// IssueTokenPair generates a short-lived access token (15 min default) and a
// refresh token (7 day default) in a new token family, stores the refresh
// token hash, and returns both tokens as raw strings.
func (s *TokenService) IssueTokenPair(user *models.User) (accessToken, refreshToken string, err error) {
	accessToken, refreshToken, _, err = s.issueTokenPair(s.DB, user, uuid.New())
	return accessToken, refreshToken, err
}

// issueTokenPair creates a token pair in the given family using db (which may
// be a transaction) and returns the stored refresh token's ID.
func (s *TokenService) issueTokenPair(db *gorm.DB, user *models.User, familyID uuid.UUID) (accessToken, refreshToken string, tokenID uuid.UUID, err error) {
	expiryMins := s.AccessTokenExpiryMins
	if expiryMins <= 0 {
		expiryMins = 15
	}

	accessToken, err = utils.GenerateToken(
		user.ID.String(), user.Email, string(user.Role),
		s.JWTSecret, time.Duration(expiryMins)*time.Minute,
	)
	if err != nil {
		return "", "", uuid.Nil, apperrors.Internal("failed to generate access token", err)
	}

	// Generate refresh token (cryptographically random).
	refreshToken, err = generateSecureToken()
	if err != nil {
		return "", "", uuid.Nil, apperrors.Internal("failed to generate refresh token", err)
	}

	expiryDays := s.RefreshTokenExpiryDays
	if expiryDays <= 0 {
		expiryDays = 7
	}

	record := models.RefreshToken{
		UserID:    user.ID,
		TokenHash: hashToken(refreshToken),
		FamilyID:  familyID,
		ExpiresAt: time.Now().Add(time.Duration(expiryDays) * 24 * time.Hour),
	}
	if err := db.Create(&record).Error; err != nil {
		return "", "", uuid.Nil, apperrors.Internal("failed to store refresh token", err)
	}

	return accessToken, refreshToken, record.ID, nil
}

// RefreshTokens validates the provided refresh token, revokes it, issues a new
// token pair in the same family, and returns them. Rotation is atomic: of
// several concurrent refreshes with one token, exactly one succeeds. If a token
// revoked longer ago than the grace period is presented, all tokens in the
// family are revoked (replay attack detection).
func (s *TokenService) RefreshTokens(rawRefreshToken string) (accessToken, newRefreshToken string, err error) {
	tokenHash := hashToken(rawRefreshToken)

	var existingToken models.RefreshToken
	if err := s.DB.Where("token_hash = ?", tokenHash).First(&existingToken).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return "", "", apperrors.Unauthorized("invalid refresh token")
		}
		return "", "", apperrors.Internal("failed to look up refresh token", err)
	}

	if existingToken.IsRevoked() {
		if existingToken.ReplacedBy != nil && time.Since(*existingToken.RevokedAt) < refreshGracePeriod {
			return "", "", apperrors.Unauthorized("refresh token already used")
		}
		// A revoked token presented again: treat as a stolen copy and revoke the whole family.
		_ = s.RevokeTokenFamily(existingToken.FamilyID)
		return "", "", apperrors.Unauthorized("refresh token reuse detected; all sessions revoked for security")
	}

	if existingToken.IsExpired() {
		return "", "", apperrors.Unauthorized("refresh token has expired")
	}

	var user models.User
	if err := s.DB.Where("id = ?", existingToken.UserID).First(&user).Error; err != nil {
		return "", "", apperrors.Internal("failed to look up user for token refresh", err)
	}
	if !user.IsActive {
		return "", "", apperrors.Unauthorized("account is deactivated")
	}

	err = s.DB.Transaction(func(tx *gorm.DB) error {
		var newID uuid.UUID
		var issueErr error
		accessToken, newRefreshToken, newID, issueErr = s.issueTokenPair(tx, &user, existingToken.FamilyID)
		if issueErr != nil {
			return issueErr
		}
		// Conditional revoke: a concurrent refresh that already rotated this token wins; we roll back.
		res := tx.Model(&models.RefreshToken{}).
			Where("id = ? AND revoked_at IS NULL", existingToken.ID).
			Updates(map[string]interface{}{"revoked_at": time.Now(), "replaced_by": newID})
		if res.Error != nil {
			return apperrors.Internal("failed to rotate refresh token", res.Error)
		}
		if res.RowsAffected == 0 {
			return apperrors.Unauthorized("refresh token already used")
		}
		return nil
	})
	if err != nil {
		return "", "", err
	}
	return accessToken, newRefreshToken, nil
}

// RevokeAllUserTokens revokes all refresh tokens for a user (logout from all devices).
func (s *TokenService) RevokeAllUserTokens(userID uuid.UUID) error {
	now := time.Now()
	result := s.DB.Model(&models.RefreshToken{}).
		Where("user_id = ? AND revoked_at IS NULL", userID).
		Update("revoked_at", &now)

	if result.Error != nil {
		return apperrors.Internal("failed to revoke user tokens", result.Error)
	}

	return nil
}

// RevokeTokenFamily revokes all tokens in a given family. Called when a
// revoked token is presented, indicating a potential replay attack.
func (s *TokenService) RevokeTokenFamily(familyID uuid.UUID) error {
	now := time.Now()
	result := s.DB.Model(&models.RefreshToken{}).
		Where("family_id = ? AND revoked_at IS NULL", familyID).
		Update("revoked_at", &now)

	if result.Error != nil {
		return apperrors.Internal("failed to revoke token family", result.Error)
	}

	return nil
}

// hashToken returns the SHA-256 hex digest of a token string.
func hashToken(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

// generateSecureToken returns a cryptographically secure random 32-byte
// hex-encoded token string.
func generateSecureToken() (string, error) {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}
