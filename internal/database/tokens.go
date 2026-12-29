package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/model"
	_ "modernc.org/sqlite"
)

// ============================================================================
// User API Tokens & Scrobble Integrations
// ============================================================================

// GetUserTokens retrieves all API tokens created by a user.
func (d *DB) GetUserTokens(ctx context.Context, userID string) ([]model.UserToken, error) {
	query := `
		SELECT token_hash, user_id, name, token_prefix, last_used_at, created_at
		FROM user_tokens
		WHERE user_id = ?
		ORDER BY created_at DESC`
	rows, err := d.db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, fmt.Errorf("dango: get user tokens: %w", err)
	}
	defer rows.Close()

	tokens := make([]model.UserToken, 0)
	for rows.Next() {
		var t model.UserToken
		var lastUsed sql.NullTime
		if err := rows.Scan(&t.TokenHash, &t.UserID, &t.Name, &t.TokenPrefix, &lastUsed, &t.CreatedAt); err != nil {
			return nil, fmt.Errorf("dango: scan user token: %w", err)
		}
		if lastUsed.Valid {
			t.LastUsedAt = &lastUsed.Time
		}
		tokens = append(tokens, t)
	}
	return tokens, rows.Err()
}

// CreateUserToken saves a new hashed user API token.
func (d *DB) CreateUserToken(ctx context.Context, t *model.UserToken) error {
	query := `
		INSERT INTO user_tokens (token_hash, user_id, name, token_prefix, created_at)
		VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP)`
	_, err := d.db.ExecContext(ctx, query, t.TokenHash, t.UserID, t.Name, t.TokenPrefix)
	if err != nil {
		return fmt.Errorf("dango: create user token: %w", err)
	}
	return nil
}

// DeleteUserToken removes a user API token by hash for a given user.
func (d *DB) DeleteUserToken(ctx context.Context, userID, tokenHash string) error {
	query := `DELETE FROM user_tokens WHERE user_id = ? AND token_hash = ?`
	res, err := d.db.ExecContext(ctx, query, userID, tokenHash)
	if err != nil {
		return fmt.Errorf("dango: delete user token: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("dango: delete user token affected rows: %w", err)
	}
	if rows == 0 {
		return errors.New("token not found")
	}
	return nil
}

// GetUserByTokenHash resolves an active user via their API token hash.
func (d *DB) GetUserByTokenHash(ctx context.Context, tokenHash string) (*model.User, error) {
	query := `
		SELECT u.id, u.username, u.display_name, u.password_hash, u.role, u.plex_user, u.enabled, u.must_change_password, u.created_at, u.updated_at
		FROM users u
		INNER JOIN user_tokens ut ON u.id = ut.user_id
		WHERE ut.token_hash = ? AND u.enabled = 1`
	var u model.User
	var enabledInt, mustChangeInt int
	var pwHash sql.NullString
	err := d.db.QueryRowContext(ctx, query, tokenHash).Scan(
		&u.ID, &u.Username, &u.DisplayName, &pwHash, &u.Role, &u.PlexUser, &enabledInt, &mustChangeInt, &u.CreatedAt, &u.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: get user by token hash: %w", err)
	}
	u.Enabled = enabledInt == 1
	u.MustChangePassword = mustChangeInt == 1
	if pwHash.Valid {
		u.PasswordHash = pwHash.String
	}
	return &u, nil
}

// TouchUserToken updates last_used_at for an API token.
func (d *DB) TouchUserToken(ctx context.Context, tokenHash string) error {
	query := `UPDATE user_tokens SET last_used_at = CURRENT_TIMESTAMP WHERE token_hash = ?`
	_, err := d.db.ExecContext(ctx, query, tokenHash)
	if err != nil {
		return fmt.Errorf("dango: touch user token: %w", err)
	}
	return nil
}

// ErrInvalidOrExpiredPin is returned when a pairing PIN does not exist, has expired, or cannot be claimed.
var ErrInvalidOrExpiredPin = errors.New("invalid or expired pairing PIN")

// ErrPinCollision is returned when a generated pairing PIN hash already exists.
var ErrPinCollision = errors.New("pairing PIN collision")

// CreateUserTokenPin stores a hashed single-use pairing PIN, pruning expired PINs
// and keeping at most 5 active PINs per user.
func (d *DB) CreateUserTokenPin(ctx context.Context, userID, pinHash, name string, now, expiresAt time.Time) error {
	now = now.UTC()
	expiresAt = expiresAt.UTC()

	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("dango: begin create user token pin: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM user_token_pins WHERE expires_at <= ?`, now); err != nil {
		return fmt.Errorf("dango: prune expired user token pins: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM user_token_pins
		WHERE user_id = ? AND pin_hash NOT IN (
			SELECT pin_hash FROM user_token_pins
			WHERE user_id = ?
			ORDER BY created_at DESC, rowid DESC
			LIMIT 4
		)`, userID, userID); err != nil {
		return fmt.Errorf("dango: bound active user token pins: %w", err)
	}

	var exists int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM user_token_pins WHERE pin_hash = ?`, pinHash).Scan(&exists)
	if err == nil {
		return ErrPinCollision
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("dango: check user token pin collision: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO user_token_pins (pin_hash, user_id, name, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?)`, pinHash, userID, name, expiresAt, now); err != nil {
		return fmt.Errorf("dango: insert user token pin: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("dango: commit user token pin: %w", err)
	}
	return nil
}

// ClaimUserTokenPin atomically consumes an active pairing PIN and mints a personal API token.
func (d *DB) ClaimUserTokenPin(ctx context.Context, pinHash, fallbackName, tokenHash, tokenPrefix string, now time.Time) (*model.UserToken, string, error) {
	now = now.UTC()

	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, "", fmt.Errorf("dango: begin claim user token pin: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM user_token_pins WHERE expires_at <= ?`, now); err != nil {
		return nil, "", fmt.Errorf("dango: prune expired user token pins on claim: %w", err)
	}

	var (
		userID        string
		pinName       string
		username      string
		enabledInt    int
		mustChangeInt int
	)
	err = tx.QueryRowContext(ctx, `
		SELECT p.user_id, p.name, u.username, u.enabled, u.must_change_password
		FROM user_token_pins p
		INNER JOIN users u ON u.id = p.user_id
		WHERE p.pin_hash = ? AND p.expires_at > ?`, pinHash, now).Scan(&userID, &pinName, &username, &enabledInt, &mustChangeInt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrInvalidOrExpiredPin
	}
	if err != nil {
		return nil, "", fmt.Errorf("dango: lookup user token pin: %w", err)
	}

	res, err := tx.ExecContext(ctx, `DELETE FROM user_token_pins WHERE pin_hash = ?`, pinHash)
	if err != nil {
		return nil, "", fmt.Errorf("dango: consume user token pin: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, "", fmt.Errorf("dango: check consumed user token pin: %w", err)
	}
	if affected != 1 {
		return nil, "", ErrInvalidOrExpiredPin
	}

	if enabledInt != 1 || mustChangeInt == 1 {
		if err := tx.Commit(); err != nil {
			return nil, "", fmt.Errorf("dango: commit burned user token pin: %w", err)
		}
		return nil, "", ErrInvalidOrExpiredPin
	}

	tokenName := strings.TrimSpace(pinName)
	if tokenName == "" {
		tokenName = strings.TrimSpace(fallbackName)
	}
	if tokenName == "" {
		tokenName = "KOReader"
	}
	if runes := []rune(tokenName); len(runes) > 80 {
		tokenName = string(runes[:80])
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO user_tokens (token_hash, user_id, name, token_prefix, created_at)
		VALUES (?, ?, ?, ?, ?)`, tokenHash, userID, tokenName, tokenPrefix, now); err != nil {
		return nil, "", fmt.Errorf("dango: insert token from pairing pin: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, "", fmt.Errorf("dango: commit claimed user token pin: %w", err)
	}

	return &model.UserToken{
		TokenHash:   tokenHash,
		UserID:      userID,
		Name:        tokenName,
		TokenPrefix: tokenPrefix,
		CreatedAt:   now,
	}, username, nil
}
