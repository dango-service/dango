package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/dango-service/dango/internal/model"
	_ "modernc.org/sqlite"
)

// CountUsers returns the total count of registered accounts.
func (d *DB) CountUsers(ctx context.Context) (int, error) {
	var count int
	err := d.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM users").Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("dango: count users: %w", err)
	}
	return count, nil
}

// CreateUser inserts a new user record.
func (d *DB) CreateUser(ctx context.Context, u *model.User) error {
	query := `
		INSERT INTO users (id, username, display_name, password_hash, role, plex_user, enabled, must_change_password, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`
	now := time.Now().UTC()
	u.CreatedAt = now
	u.UpdatedAt = now

	enabledInt := 1
	if !u.Enabled {
		enabledInt = 0
	}
	mustChangeInt := 0
	if u.MustChangePassword {
		mustChangeInt = 1
	}

	_, err := d.db.ExecContext(ctx, query, u.ID, u.Username, u.DisplayName, u.PasswordHash, u.Role, u.PlexUser, enabledInt, mustChangeInt, u.CreatedAt, u.UpdatedAt)
	if err != nil {
		return fmt.Errorf("dango: create user: %w", err)
	}
	return nil
}

// GetUserByUsername retrieves a user by exact username.
func (d *DB) GetUserByUsername(ctx context.Context, username string) (*model.User, error) {
	query := `
		SELECT id, username, display_name, password_hash, role, plex_user, enabled, must_change_password, created_at, updated_at
		FROM users
		WHERE username = ?
	`
	u := &model.User{}
	var enabledInt, mustChangeInt int
	var pwHash sql.NullString

	err := d.db.QueryRowContext(ctx, query, username).Scan(
		&u.ID, &u.Username, &u.DisplayName, &pwHash, &u.Role, &u.PlexUser, &enabledInt, &mustChangeInt, &u.CreatedAt, &u.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: get user by username: %w", err)
	}

	u.Enabled = enabledInt == 1
	u.MustChangePassword = mustChangeInt == 1
	if pwHash.Valid {
		u.PasswordHash = pwHash.String
	}
	return u, nil
}

// GetUserByID retrieves a user by UUID.
func (d *DB) GetUserByID(ctx context.Context, id string) (*model.User, error) {
	query := `
		SELECT id, username, display_name, password_hash, role, plex_user, enabled, must_change_password, created_at, updated_at
		FROM users
		WHERE id = ?
	`
	u := &model.User{}
	var enabledInt, mustChangeInt int
	var pwHash sql.NullString

	err := d.db.QueryRowContext(ctx, query, id).Scan(
		&u.ID, &u.Username, &u.DisplayName, &pwHash, &u.Role, &u.PlexUser, &enabledInt, &mustChangeInt, &u.CreatedAt, &u.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: get user by id: %w", err)
	}

	u.Enabled = enabledInt == 1
	u.MustChangePassword = mustChangeInt == 1
	if pwHash.Valid {
		u.PasswordHash = pwHash.String
	}
	return u, nil
}

// GetAllUsers retrieves all registered accounts ordered by creation date.
func (d *DB) GetAllUsers(ctx context.Context) ([]model.User, error) {
	query := `
		SELECT id, username, display_name, password_hash, role, plex_user, enabled, must_change_password, created_at, updated_at
		FROM users
		ORDER BY created_at ASC`
	rows, err := d.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("dango: get all users: %w", err)
	}
	defer rows.Close()

	var users []model.User
	for rows.Next() {
		var u model.User
		var enabledInt, mustChangeInt int
		var pwHash sql.NullString
		if err := rows.Scan(
			&u.ID, &u.Username, &u.DisplayName, &pwHash, &u.Role, &u.PlexUser, &enabledInt, &mustChangeInt, &u.CreatedAt, &u.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("dango: scan user: %w", err)
		}
		u.Enabled = enabledInt == 1
		u.MustChangePassword = mustChangeInt == 1
		if pwHash.Valid {
			u.PasswordHash = pwHash.String
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

// UpdateUser updates username, display_name, and plex_user for an existing user.
func (d *DB) UpdateUser(ctx context.Context, u *model.User) error {
	query := `
		UPDATE users
		SET username = ?, display_name = ?, plex_user = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ?`
	_, err := d.db.ExecContext(ctx, query, u.Username, u.DisplayName, u.PlexUser, u.ID)
	if err != nil {
		return fmt.Errorf("dango: update user %s: %w", u.ID, err)
	}
	return nil
}

// UpdateUserStatus enables or disables a user account.
func (d *DB) UpdateUserStatus(ctx context.Context, username string, enabled bool) error {
	enabledInt := 0
	if enabled {
		enabledInt = 1
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("dango: begin user status update for %s: %w", username, err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE users SET enabled = ?, updated_at = CURRENT_TIMESTAMP WHERE username = ?`, enabledInt, username)
	if err != nil {
		return fmt.Errorf("dango: update user status for %s: %w", username, err)
	}
	if changed, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("dango: check user status update for %s: %w", username, err)
	} else if changed == 0 {
		return fmt.Errorf("dango: user %s not found", username)
	}
	if !enabled {
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_sessions WHERE user_id = (SELECT id FROM users WHERE username = ?)`, username); err != nil {
			return fmt.Errorf("dango: revoke sessions for disabled user %s: %w", username, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_tokens WHERE user_id = (SELECT id FROM users WHERE username = ?)`, username); err != nil {
			return fmt.Errorf("dango: revoke API tokens for disabled user %s: %w", username, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_token_pins WHERE user_id = (SELECT id FROM users WHERE username = ?)`, username); err != nil {
			return fmt.Errorf("dango: revoke pairing PINs for disabled user %s: %w", username, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("dango: commit user status update for %s: %w", username, err)
	}
	return nil
}

// UpdateUserPassword updates the password hash for a user.
func (d *DB) UpdateUserPassword(ctx context.Context, username, passwordHash string) error {
	query := `UPDATE users SET password_hash = ?, must_change_password = 0, updated_at = CURRENT_TIMESTAMP WHERE username = ?`
	_, err := d.db.ExecContext(ctx, query, passwordHash, username)
	if err != nil {
		return fmt.Errorf("dango: update user password for %s: %w", username, err)
	}
	return nil
}

// UpdateUserPasswordAndRevokeSessions changes a password and marks whether the
// user must replace a temporary password. It revokes other sessions and can
// revoke API tokens when this is a reset or a forced password change.
func (d *DB) UpdateUserPasswordAndRevokeSessions(ctx context.Context, username, passwordHash string, mustChange bool, keepTokenHash string, revokeAPITokens bool) error {
	mustChangeInt := 0
	if mustChange {
		mustChangeInt = 1
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("dango: begin password update: %w", err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ?, must_change_password = ?, updated_at = CURRENT_TIMESTAMP WHERE username = ?`, passwordHash, mustChangeInt, username)
	if err != nil {
		return fmt.Errorf("dango: update user password for %s: %w", username, err)
	}
	if changed, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("dango: check password update for %s: %w", username, err)
	} else if changed == 0 {
		return fmt.Errorf("dango: user %s not found", username)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_sessions WHERE user_id = (SELECT id FROM users WHERE username = ?) AND token_hash <> ?`, username, keepTokenHash); err != nil {
		return fmt.Errorf("dango: revoke sessions after password update: %w", err)
	}
	if revokeAPITokens {
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_tokens WHERE user_id = (SELECT id FROM users WHERE username = ?)`, username); err != nil {
			return fmt.Errorf("dango: revoke API tokens after password reset: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_token_pins WHERE user_id = (SELECT id FROM users WHERE username = ?)`, username); err != nil {
			return fmt.Errorf("dango: revoke pairing PINs after password reset: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("dango: commit password update: %w", err)
	}
	return nil
}

// DeleteUser permanently deletes a user account and cascades all associations.
func (d *DB) DeleteUser(ctx context.Context, username string) error {
	query := `DELETE FROM users WHERE username = ?`
	_, err := d.db.ExecContext(ctx, query, username)
	if err != nil {
		return fmt.Errorf("dango: delete user %s: %w", username, err)
	}
	return nil
}

// CreateSession inserts an active session token digest.
func (d *DB) CreateSession(ctx context.Context, s *model.UserSession) error {
	query := `
		INSERT INTO user_sessions (token_hash, user_id, expires_at, created_at)
		VALUES (?, ?, ?, ?)
	`
	s.CreatedAt = time.Now().UTC()
	_, err := d.db.ExecContext(ctx, query, s.TokenHash, s.UserID, s.ExpiresAt, s.CreatedAt)
	if err != nil {
		return fmt.Errorf("dango: create session: %w", err)
	}
	return nil
}

// GetSession retrieves an active, unexpired session by token hash.
func (d *DB) GetSession(ctx context.Context, tokenHash string) (*model.UserSession, error) {
	query := `
		SELECT token_hash, user_id, expires_at, created_at
		FROM user_sessions
		WHERE token_hash = ? AND expires_at > ?
	`
	s := &model.UserSession{}
	err := d.db.QueryRowContext(ctx, query, tokenHash, time.Now().UTC()).Scan(&s.TokenHash, &s.UserID, &s.ExpiresAt, &s.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dango: get session: %w", err)
	}
	return s, nil
}

// DeleteSession removes a session on logout by token hash.
func (d *DB) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := d.db.ExecContext(ctx, "DELETE FROM user_sessions WHERE token_hash = ?", tokenHash)
	if err != nil {
		return fmt.Errorf("dango: delete session: %w", err)
	}
	return nil
}

// PruneExpiredSessions removes expired web sessions and returns the count deleted.
func (d *DB) PruneExpiredSessions(ctx context.Context, now time.Time) (int64, error) {
	res, err := d.db.ExecContext(ctx, "DELETE FROM user_sessions WHERE expires_at <= ?", now.UTC())
	if err != nil {
		return 0, fmt.Errorf("dango: prune expired sessions: %w", err)
	}
	deleted, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("dango: count pruned sessions: %w", err)
	}
	return deleted, nil
}
