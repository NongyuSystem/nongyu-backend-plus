package metaverse

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGRepo 是基于 pgxpool 的 Postgres 存储实现。
type PGRepo struct {
	pool *pgxpool.Pool
}

// NewPGRepo 创建 Postgres 仓库。
func NewPGRepo(pool *pgxpool.Pool) *PGRepo {
	return &PGRepo{pool: pool}
}

func (p *PGRepo) GetMapByKey(ctx context.Context, mapKey string) (Map, error) {
	var m Map
	var spawnRaw, boundsRaw []byte
	err := p.pool.QueryRow(ctx, `
		SELECT id, map_key, display_name, current_version, spawn_json, bounds_json, updated_at
		FROM metaverse_maps
		WHERE map_key = $1
	`, mapKey).Scan(&m.ID, &m.MapKey, &m.DisplayName, &m.CurrentVersion, &spawnRaw, &boundsRaw, &m.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Map{}, ErrNotFound
	}
	if err != nil {
		return Map{}, err
	}
	_ = json.Unmarshal(spawnRaw, &m.Spawn)
	m.Bounds = DefaultBounds()
	_ = json.Unmarshal(boundsRaw, &m.Bounds)
	return m, nil
}

func (p *PGRepo) GetMapByID(ctx context.Context, mapID int64) (Map, error) {
	var m Map
	var spawnRaw, boundsRaw []byte
	err := p.pool.QueryRow(ctx, `
		SELECT id, map_key, display_name, current_version, spawn_json, bounds_json, updated_at
		FROM metaverse_maps
		WHERE id = $1
	`, mapID).Scan(&m.ID, &m.MapKey, &m.DisplayName, &m.CurrentVersion, &spawnRaw, &boundsRaw, &m.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Map{}, ErrNotFound
	}
	if err != nil {
		return Map{}, err
	}
	_ = json.Unmarshal(spawnRaw, &m.Spawn)
	m.Bounds = DefaultBounds()
	_ = json.Unmarshal(boundsRaw, &m.Bounds)
	return m, nil
}

func (p *PGRepo) GetMapVersion(ctx context.Context, mapID int64, version int) (MapVersion, error) {
	var mv MapVersion
	err := p.pool.QueryRow(ctx, `
		SELECT id, map_id, version, manifest_json, published_by, published_at
		FROM metaverse_map_versions
		WHERE map_id = $1 AND version = $2
	`, mapID, version).Scan(&mv.ID, &mv.MapID, &mv.Version, &mv.ManifestJSON, &mv.PublishedBy, &mv.PublishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return MapVersion{}, ErrNotFound
	}
	if err != nil {
		return MapVersion{}, err
	}
	return mv, nil
}

func (p *PGRepo) PublishMapVersion(ctx context.Context, mapID int64, manifestJSON string, publishedBy *int64, spawn Vec3, bounds Bounds) (MapVersion, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return MapVersion{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	spawnRaw, _ := json.Marshal(spawn)
	boundsRaw, _ := json.Marshal(bounds)

	var nextVer int
	err = tx.QueryRow(ctx, `
		UPDATE metaverse_maps
		SET current_version = current_version + 1,
		    spawn_json = $2,
		    bounds_json = $3,
		    updated_at = NOW()
		WHERE id = $1
		RETURNING current_version
	`, mapID, spawnRaw, boundsRaw).Scan(&nextVer)
	if errors.Is(err, pgx.ErrNoRows) {
		return MapVersion{}, ErrNotFound
	}
	if err != nil {
		return MapVersion{}, err
	}

	var mv MapVersion
	err = tx.QueryRow(ctx, `
		INSERT INTO metaverse_map_versions (map_id, version, manifest_json, published_by)
		VALUES ($1, $2, $3, $4)
		RETURNING id, map_id, version, manifest_json, published_by, published_at
	`, mapID, nextVer, manifestJSON, publishedBy).Scan(
		&mv.ID, &mv.MapID, &mv.Version, &mv.ManifestJSON, &mv.PublishedBy, &mv.PublishedAt,
	)
	if err != nil {
		return MapVersion{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return MapVersion{}, err
	}
	return mv, nil
}

func (p *PGRepo) ListRooms(ctx context.Context, roomType RoomType) ([]Room, error) {
	query := `
		SELECT r.id, r.room_key, r.room_type, r.map_id, m.map_key, r.owner_user_id,
		       r.title, r.visibility, r.password_hash, r.max_players, r.status,
		       r.created_at, r.updated_at
		FROM metaverse_rooms r
		JOIN metaverse_maps m ON m.id = r.map_id
		WHERE r.status = 'active'
	`
	var args []any
	if roomType != "" {
		query += ` AND r.room_type = $1`
		args = append(args, string(roomType))
	}
	query += ` ORDER BY r.room_key ASC`

	rows, err := p.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Room
	for rows.Next() {
		var r Room
		if err := rows.Scan(
			&r.ID, &r.RoomKey, &r.RoomType, &r.MapID, &r.MapKey, &r.OwnerUserID,
			&r.Title, &r.Visibility, &r.PasswordHash, &r.MaxPlayers, &r.Status,
			&r.CreatedAt, &r.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (p *PGRepo) GetRoomByKey(ctx context.Context, roomKey string) (Room, error) {
	var r Room
	err := p.pool.QueryRow(ctx, `
		SELECT r.id, r.room_key, r.room_type, r.map_id, m.map_key, r.owner_user_id,
		       r.title, r.visibility, r.password_hash, r.max_players, r.status,
		       r.created_at, r.updated_at
		FROM metaverse_rooms r
		JOIN metaverse_maps m ON m.id = r.map_id
		WHERE r.room_key = $1 AND r.status = 'active'
	`, roomKey).Scan(
		&r.ID, &r.RoomKey, &r.RoomType, &r.MapID, &r.MapKey, &r.OwnerUserID,
		&r.Title, &r.Visibility, &r.PasswordHash, &r.MaxPlayers, &r.Status,
		&r.CreatedAt, &r.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Room{}, ErrNotFound
	}
	if err != nil {
		return Room{}, err
	}
	return r, nil
}

func (p *PGRepo) GetPersonalRoomByOwner(ctx context.Context, ownerUserID int64) (Room, error) {
	var r Room
	err := p.pool.QueryRow(ctx, `
		SELECT r.id, r.room_key, r.room_type, r.map_id, m.map_key, r.owner_user_id,
		       r.title, r.visibility, r.password_hash, r.max_players, r.status,
		       r.created_at, r.updated_at
		FROM metaverse_rooms r
		JOIN metaverse_maps m ON m.id = r.map_id
		WHERE r.room_type = 'personal' AND r.owner_user_id = $1 AND r.status = 'active'
	`, ownerUserID).Scan(
		&r.ID, &r.RoomKey, &r.RoomType, &r.MapID, &r.MapKey, &r.OwnerUserID,
		&r.Title, &r.Visibility, &r.PasswordHash, &r.MaxPlayers, &r.Status,
		&r.CreatedAt, &r.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Room{}, ErrNotFound
	}
	if err != nil {
		return Room{}, err
	}
	return r, nil
}

func (p *PGRepo) CreateRoom(ctx context.Context, r Room) (Room, error) {
	if r.MaxPlayers <= 0 {
		r.MaxPlayers = DefaultMaxPlayers
	}
	if r.Visibility == "" {
		r.Visibility = VisibilityPublic
	}
	if r.Status == "" {
		r.Status = RoomStatusActive
	}
	err := p.pool.QueryRow(ctx, `
		INSERT INTO metaverse_rooms (room_key, room_type, map_id, owner_user_id, title, visibility, password_hash, max_players, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (room_key) DO UPDATE SET updated_at = metaverse_rooms.updated_at
		RETURNING id, created_at, updated_at
	`, r.RoomKey, string(r.RoomType), r.MapID, r.OwnerUserID, r.Title, string(r.Visibility), r.PasswordHash, r.MaxPlayers, string(r.Status)).
		Scan(&r.ID, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return Room{}, err
	}
	return r, nil
}

func (p *PGRepo) UpdateRoom(ctx context.Context, roomKey string, title string, visibility Visibility, passwordHash *string) (Room, error) {
	cur, err := p.GetRoomByKey(ctx, roomKey)
	if err != nil {
		return Room{}, err
	}
	if title != "" {
		cur.Title = title
	}
	if visibility != "" {
		cur.Visibility = visibility
	}
	if passwordHash != nil {
		cur.PasswordHash = *passwordHash
	}
	err = p.pool.QueryRow(ctx, `
		UPDATE metaverse_rooms
		SET title = $2, visibility = $3, password_hash = $4, updated_at = NOW()
		WHERE room_key = $1 AND status = 'active'
		RETURNING updated_at
	`, roomKey, cur.Title, string(cur.Visibility), cur.PasswordHash).Scan(&cur.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Room{}, ErrNotFound
	}
	if err != nil {
		return Room{}, err
	}
	return cur, nil
}

func (p *PGRepo) UpsertAvatar(ctx context.Context, a Avatar) (Avatar, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return Avatar{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if a.IsCurrent {
		if _, err := tx.Exec(ctx, `
			UPDATE metaverse_avatars SET is_current = FALSE WHERE user_id = $1 AND is_current = TRUE
		`, a.UserID); err != nil {
			return Avatar{}, err
		}
	}
	if a.Status == "" {
		a.Status = AvatarStatusActive
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO metaverse_avatars (user_id, sha256, object_key, size_bytes, triangle_count, status, is_current)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (user_id, sha256) DO UPDATE
		SET is_current = CASE WHEN metaverse_avatars.status = 'active' AND EXCLUDED.is_current THEN TRUE ELSE metaverse_avatars.is_current END
		RETURNING id, user_id, sha256, object_key, size_bytes, triangle_count, status, is_current, created_at
	`, a.UserID, a.SHA256, a.ObjectKey, a.SizeBytes, a.TriangleCount, string(a.Status), a.IsCurrent).
		Scan(&a.ID, &a.UserID, &a.SHA256, &a.ObjectKey, &a.SizeBytes, &a.TriangleCount, &a.Status, &a.IsCurrent, &a.CreatedAt)
	if err != nil {
		return Avatar{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Avatar{}, err
	}
	return a, nil
}

func (p *PGRepo) ListAvatarsByUser(ctx context.Context, userID int64) ([]Avatar, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id, user_id, sha256, object_key, size_bytes, triangle_count, status, is_current, created_at
		FROM metaverse_avatars
		WHERE user_id = $1
		ORDER BY created_at DESC
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Avatar
	for rows.Next() {
		var a Avatar
		if err := rows.Scan(&a.ID, &a.UserID, &a.SHA256, &a.ObjectKey, &a.SizeBytes, &a.TriangleCount, &a.Status, &a.IsCurrent, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (p *PGRepo) GetAvatarBySHA(ctx context.Context, sha string) (Avatar, error) {
	var a Avatar
	err := p.pool.QueryRow(ctx, `
		SELECT id, user_id, sha256, object_key, size_bytes, triangle_count, status, is_current, created_at
		FROM metaverse_avatars
		WHERE sha256 = $1 AND status = 'active'
		ORDER BY id ASC
		LIMIT 1
	`, sha).Scan(&a.ID, &a.UserID, &a.SHA256, &a.ObjectKey, &a.SizeBytes, &a.TriangleCount, &a.Status, &a.IsCurrent, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Avatar{}, ErrNotFound
	}
	if err != nil {
		return Avatar{}, err
	}
	return a, nil
}

func (p *PGRepo) GetCurrentAvatar(ctx context.Context, userID int64) (Avatar, error) {
	var a Avatar
	err := p.pool.QueryRow(ctx, `
		SELECT id, user_id, sha256, object_key, size_bytes, triangle_count, status, is_current, created_at
		FROM metaverse_avatars
		WHERE user_id = $1 AND is_current = TRUE AND status = 'active'
		LIMIT 1
	`, userID).Scan(&a.ID, &a.UserID, &a.SHA256, &a.ObjectKey, &a.SizeBytes, &a.TriangleCount, &a.Status, &a.IsCurrent, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Avatar{}, ErrNotFound
	}
	if err != nil {
		return Avatar{}, err
	}
	return a, nil
}

func (p *PGRepo) SetCurrentAvatar(ctx context.Context, userID int64, sha string) (Avatar, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return Avatar{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var exists bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM metaverse_avatars WHERE user_id = $1 AND sha256 = $2 AND status = 'active'
		)
	`, userID, sha).Scan(&exists); err != nil {
		return Avatar{}, err
	}
	if !exists {
		return Avatar{}, ErrNotFound
	}

	if _, err := tx.Exec(ctx, `
		UPDATE metaverse_avatars SET is_current = FALSE WHERE user_id = $1 AND is_current = TRUE
	`, userID); err != nil {
		return Avatar{}, err
	}
	var a Avatar
	err = tx.QueryRow(ctx, `
		UPDATE metaverse_avatars
		SET is_current = TRUE
		WHERE user_id = $1 AND sha256 = $2 AND status = 'active'
		RETURNING id, user_id, sha256, object_key, size_bytes, triangle_count, status, is_current, created_at
	`, userID, sha).Scan(&a.ID, &a.UserID, &a.SHA256, &a.ObjectKey, &a.SizeBytes, &a.TriangleCount, &a.Status, &a.IsCurrent, &a.CreatedAt)
	if err != nil {
		return Avatar{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Avatar{}, err
	}
	return a, nil
}

func (p *PGRepo) RejectAvatar(ctx context.Context, avatarID int64) (Avatar, error) {
	var a Avatar
	err := p.pool.QueryRow(ctx, `
		UPDATE metaverse_avatars
		SET status = 'rejected', is_current = FALSE
		WHERE id = $1
		RETURNING id, user_id, sha256, object_key, size_bytes, triangle_count, status, is_current, created_at
	`, avatarID).Scan(&a.ID, &a.UserID, &a.SHA256, &a.ObjectKey, &a.SizeBytes, &a.TriangleCount, &a.Status, &a.IsCurrent, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Avatar{}, ErrNotFound
	}
	if err != nil {
		return Avatar{}, err
	}
	return a, nil
}
