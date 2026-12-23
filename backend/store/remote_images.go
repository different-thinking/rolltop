// File overview: User-scoped remote image cache metadata.

package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ErrRemoteImageBlobGone reports that the blob a cache row would reference was
// removed before the row could be written, so recording it would dangle.
var ErrRemoteImageBlobGone = errors.New("remote image blob was removed before caching")

const (
	// RemoteImageStatusPending is an image a rendered message refers to and
	// nobody has looked at yet: the address is known, nothing was fetched.
	RemoteImageStatusPending = "pending"
	RemoteImageStatusOK      = "ok"
	RemoteImageStatusError   = "error"
	RemoteImageStatusBlocked = "blocked"
)

// GetRemoteImageCacheByHash loads one cached remote image row for a user/hash.
func (s *Store) GetRemoteImageCacheByHash(ctx context.Context, userID int64, urlHash string) (RemoteImageCache, error) {
	var item RemoteImageCache
	var fetched, expires, created, updated int64
	err := s.mustDataDB(ctx, userID).QueryRowContext(ctx, `SELECT id, user_id, url_hash, url, blob_id, blob_path, content_type, size, status, error, fetched_at, expires_at, created_at, updated_at
		FROM remote_image_cache WHERE user_id = ? AND url_hash = ?`, userID, urlHash).
		Scan(&item.ID, &item.UserID, &item.URLHash, &item.URL, &item.BlobID, &item.BlobPath, &item.ContentType, &item.Size, &item.Status, &item.Error, &fetched, &expires, &created, &updated)
	item.FetchedAt = unixTime(fetched)
	item.ExpiresAt = unixTime(expires)
	item.CreatedAt = unixTime(created)
	item.UpdatedAt = unixTime(updated)
	return item, err
}

// RememberRemoteImage records the address behind a hash without fetching it, so
// the image route can fetch it once the picture is really shown. A row that
// exists already keeps everything it says.
func (s *Store) RememberRemoteImage(ctx context.Context, userID int64, urlHash, url string) error {
	ts := nowUnix()
	_, err := s.mustDataDB(ctx, userID).ExecContext(ctx, `INSERT INTO remote_image_cache (user_id, url_hash, url, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(user_id, url_hash) DO NOTHING`,
		userID, urlHash, url, RemoteImageStatusPending, ts, ts)
	return err
}

// ForgetRemoteImageFile puts an image whose stored file is gone back to not
// fetched yet.
func (s *Store) ForgetRemoteImageFile(ctx context.Context, userID int64, urlHash string) error {
	_, err := s.mustDataDB(ctx, userID).ExecContext(ctx, `UPDATE remote_image_cache
		SET status = ?, blob_id = 0, blob_path = '', size = 0, expires_at = 0, updated_at = ?
		WHERE user_id = ? AND url_hash = ? AND status = ?`,
		RemoteImageStatusPending, nowUnix(), userID, urlHash, RemoteImageStatusOK)
	return err
}

// UpsertRemoteImageCache records the latest fetch/block/failure state for a URL.
func (s *Store) UpsertRemoteImageCache(ctx context.Context, item RemoteImageCache) (RemoteImageCache, error) {
	ts := nowUnix()
	if item.Status == "" {
		item.Status = RemoteImageStatusError
	}
	if item.CreatedAt.IsZero() {
		item.CreatedAt = unixTime(ts)
	}
	db := s.mustDataDB(ctx, item.UserID)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return RemoteImageCache{}, err
	}
	defer tx.Rollback()
	// remote_image_cache has no foreign key to blobs, so — unlike messages and
	// attachments — a concurrent blob cleanup is not blocked from deleting the
	// blob this row is about to reference. Take FOR SHARE on the blob row (what
	// a foreign key's key-share lock would do) so the cleanup's FOR UPDATE waits
	// for us, and if the blob was already removed, refuse to record a dangling
	// reference rather than point the cache at a deleted file.
	if item.BlobID != 0 {
		var exists int
		lockErr := tx.QueryRowContext(ctx, `SELECT 1 FROM blobs WHERE user_id = ? AND id = ? FOR SHARE`,
			item.UserID, item.BlobID).Scan(&exists)
		if errors.Is(lockErr, sql.ErrNoRows) {
			return RemoteImageCache{}, ErrRemoteImageBlobGone
		}
		if lockErr != nil {
			return RemoteImageCache{}, lockErr
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO remote_image_cache
			(user_id, url_hash, url, blob_id, blob_path, content_type, size, status, error, fetched_at, expires_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, url_hash) DO UPDATE SET
			url = excluded.url,
			blob_id = excluded.blob_id,
			blob_path = excluded.blob_path,
			content_type = excluded.content_type,
			size = excluded.size,
			status = excluded.status,
			error = excluded.error,
			fetched_at = excluded.fetched_at,
			expires_at = excluded.expires_at,
			updated_at = excluded.updated_at`,
		item.UserID, item.URLHash, item.URL, item.BlobID, item.BlobPath, item.ContentType, item.Size, item.Status, item.Error,
		timeUnix(item.FetchedAt), timeUnix(item.ExpiresAt), timeUnix(item.CreatedAt), ts)
	if err != nil {
		return RemoteImageCache{}, err
	}
	if err := tx.Commit(); err != nil {
		return RemoteImageCache{}, err
	}
	return s.GetRemoteImageCacheByHash(ctx, item.UserID, item.URLHash)
}

// RemoteImageCacheFresh reports whether a cache row should suppress a fetch now.
func RemoteImageCacheFresh(item RemoteImageCache, nowUnix int64) bool {
	if item.Status == "" || item.Status == RemoteImageStatusPending {
		return false
	}
	if item.ExpiresAt.IsZero() {
		return item.Status == RemoteImageStatusOK
	}
	return item.ExpiresAt.Unix() > nowUnix
}

func timeUnix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UTC().Unix()
}
