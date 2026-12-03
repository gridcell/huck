// Package state stores deploy history, current environments and backups in SQLite.
package state

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gridcell/huck/internal/config"
	_ "modernc.org/sqlite"
)

// Store wraps the SQLite database.
type Store struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS deploys (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  app         TEXT NOT NULL,
  env         TEXT NOT NULL,
  release     TEXT NOT NULL,
  kind        TEXT NOT NULL,          -- deploy | rollback
  status      TEXT NOT NULL,          -- running | success | failed
  image       TEXT NOT NULL DEFAULT '',
  git_sha     TEXT NOT NULL DEFAULT '',
  actor       TEXT NOT NULL DEFAULT '',
  message     TEXT NOT NULL DEFAULT '',
  spec        TEXT NOT NULL,
  log_path    TEXT NOT NULL DEFAULT '',
  started_at  INTEGER NOT NULL,
  finished_at INTEGER
);
CREATE INDEX IF NOT EXISTS deploys_app_env ON deploys(app, env, id);

CREATE TABLE IF NOT EXISTS envs (
  app        TEXT NOT NULL,
  env        TEXT NOT NULL,
  release    TEXT NOT NULL,
  spec       TEXT NOT NULL,
  basic_hash TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL,
  PRIMARY KEY (app, env)
);

CREATE TABLE IF NOT EXISTS backups (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  app        TEXT NOT NULL,
  env        TEXT NOT NULL,
  volume     TEXT NOT NULL,
  reason     TEXT NOT NULL,           -- manual | scheduled | pre-restore | asset-sync
  file       TEXT NOT NULL,
  size       INTEGER NOT NULL DEFAULT 0,
  remote     TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS backups_app_env ON backups(app, env, id);
`

// Open opens (and migrates) the database at path.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("open state db: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Deploy is one row of deploy history.
type Deploy struct {
	ID         int64        `json:"id"`
	App        string       `json:"app"`
	Env        string       `json:"env"`
	Release    string       `json:"release"`
	Kind       string       `json:"kind"`
	Status     string       `json:"status"`
	Image      string       `json:"image"`
	GitSHA     string       `json:"git_sha"`
	Actor      string       `json:"actor"`
	Message    string       `json:"message"`
	Spec       *config.Spec `json:"-"`
	LogPath    string       `json:"-"`
	StartedAt  time.Time    `json:"started_at"`
	FinishedAt *time.Time   `json:"finished_at,omitempty"`
}

// Duration returns how long the deploy took (or has been running).
func (d *Deploy) Duration() time.Duration {
	end := time.Now()
	if d.FinishedAt != nil {
		end = *d.FinishedAt
	}
	return end.Sub(d.StartedAt).Round(time.Second)
}

// StartDeploy inserts a running deploy and returns its id.
func (s *Store) StartDeploy(d *Deploy) (int64, error) {
	spec, err := json.Marshal(d.Spec)
	if err != nil {
		return 0, err
	}
	res, err := s.db.Exec(`INSERT INTO deploys (app, env, release, kind, status, image, git_sha, actor, message, spec, log_path, started_at)
		VALUES (?, ?, ?, ?, 'running', ?, ?, ?, ?, ?, ?, ?)`,
		d.App, d.Env, d.Release, d.Kind, d.Image, d.GitSHA, d.Actor, d.Message, string(spec), d.LogPath, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// FinishDeploy records the result of a deploy.
func (s *Store) FinishDeploy(id int64, status, message string) error {
	_, err := s.db.Exec(`UPDATE deploys SET status = ?, message = CASE WHEN ? = '' THEN message ELSE ? END, finished_at = ? WHERE id = ?`,
		status, message, message, time.Now().Unix(), id)
	return err
}

// FailStaleDeploys marks running deploys of an app/env as failed. Called once
// the deploy lock is held: any deploy still "running" died without finishing.
func (s *Store) FailStaleDeploys(app, env string) error {
	_, err := s.db.Exec(`UPDATE deploys SET status = 'failed', message = 'interrupted', finished_at = ? WHERE app = ? AND env = ? AND status = 'running'`,
		time.Now().Unix(), app, env)
	return err
}

const deployCols = `id, app, env, release, kind, status, image, git_sha, actor, message, spec, log_path, started_at, finished_at`

func scanDeploy(row interface{ Scan(...any) error }) (*Deploy, error) {
	var d Deploy
	var spec string
	var started int64
	var finished sql.NullInt64
	if err := row.Scan(&d.ID, &d.App, &d.Env, &d.Release, &d.Kind, &d.Status, &d.Image, &d.GitSHA, &d.Actor, &d.Message, &spec, &d.LogPath, &started, &finished); err != nil {
		return nil, err
	}
	d.StartedAt = time.Unix(started, 0)
	if finished.Valid {
		t := time.Unix(finished.Int64, 0)
		d.FinishedAt = &t
	}
	d.Spec = &config.Spec{}
	if err := json.Unmarshal([]byte(spec), d.Spec); err != nil {
		return nil, err
	}
	return &d, nil
}

// History returns deploys, newest first. Empty app/env means all.
func (s *Store) History(app, env string, limit int) ([]*Deploy, error) {
	rows, err := s.db.Query(`SELECT `+deployCols+` FROM deploys
		WHERE (? = '' OR app = ?) AND (? = '' OR env = ?) ORDER BY id DESC LIMIT ?`,
		app, app, env, env, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Deploy
	for rows.Next() {
		d, err := scanDeploy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// GetDeploy returns one deploy by id.
func (s *Store) GetDeploy(id int64) (*Deploy, error) {
	d, err := scanDeploy(s.db.QueryRow(`SELECT `+deployCols+` FROM deploys WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("deploy %d not found", id)
	}
	return d, err
}

// SuccessfulRelease returns the latest successful deploy of a given release.
func (s *Store) SuccessfulRelease(app, env, release string) (*Deploy, error) {
	d, err := scanDeploy(s.db.QueryRow(`SELECT `+deployCols+` FROM deploys
		WHERE app = ? AND env = ? AND release = ? AND status = 'success' ORDER BY id DESC LIMIT 1`, app, env, release))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("no successful deploy of release %s for %s-%s", release, app, env)
	}
	return d, err
}

// Releases returns distinct successfully deployed releases, newest first.
func (s *Store) Releases(app, env string) ([]string, error) {
	rows, err := s.db.Query(`SELECT release FROM deploys WHERE app = ? AND env = ? AND status = 'success'
		GROUP BY release ORDER BY MAX(id) DESC`, app, env)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PruneHistory deletes deploy rows beyond the newest keep for an app/env and
// returns the log paths of the deleted rows.
func (s *Store) PruneHistory(app, env string, keep int) ([]string, error) {
	rows, err := s.db.Query(`SELECT log_path FROM deploys WHERE app = ? AND env = ? AND status != 'running'
		AND id NOT IN (SELECT id FROM deploys WHERE app = ? AND env = ? ORDER BY id DESC LIMIT ?)`, app, env, app, env, keep)
	if err != nil {
		return nil, err
	}
	var logs []string
	for rows.Next() {
		var p string
		rows.Scan(&p)
		logs = append(logs, p)
	}
	rows.Close()
	_, err = s.db.Exec(`DELETE FROM deploys WHERE app = ? AND env = ? AND status != 'running'
		AND id NOT IN (SELECT id FROM deploys WHERE app = ? AND env = ? ORDER BY id DESC LIMIT ?)`, app, env, app, env, keep)
	return logs, err
}

// Env is the current state of one app environment.
type Env struct {
	App       string
	Env       string
	Release   string
	Spec      *config.Spec
	BasicHash string
	UpdatedAt time.Time
}

// PutEnv records the live release of an app environment.
func (s *Store) PutEnv(e *Env) error {
	spec, err := json.Marshal(e.Spec)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO envs (app, env, release, spec, basic_hash, updated_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (app, env) DO UPDATE SET release = excluded.release, spec = excluded.spec,
		basic_hash = excluded.basic_hash, updated_at = excluded.updated_at`,
		e.App, e.Env, e.Release, string(spec), e.BasicHash, time.Now().Unix())
	return err
}

// DeleteEnv removes an app environment and its history.
func (s *Store) DeleteEnv(app, env string) error {
	_, err := s.db.Exec(`DELETE FROM envs WHERE app = ? AND env = ?`, app, env)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`DELETE FROM deploys WHERE app = ? AND env = ?`, app, env)
	return err
}

// DeleteEnvOnly removes the live-environment row but keeps history.
func (s *Store) DeleteEnvOnly(app, env string) error {
	_, err := s.db.Exec(`DELETE FROM envs WHERE app = ? AND env = ?`, app, env)
	return err
}

// GetEnv returns one environment, or nil if it was never deployed.
func (s *Store) GetEnv(app, env string) (*Env, error) {
	envs, err := s.envs(`WHERE app = ? AND env = ?`, app, env)
	if err != nil || len(envs) == 0 {
		return nil, err
	}
	return envs[0], nil
}

// Envs returns all deployed environments, or those of one app.
func (s *Store) Envs(app string) ([]*Env, error) {
	return s.envs(`WHERE ? = '' OR app = ? ORDER BY app, env`, app, app)
}

func (s *Store) envs(where string, args ...any) ([]*Env, error) {
	rows, err := s.db.Query(`SELECT app, env, release, spec, basic_hash, updated_at FROM envs `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Env
	for rows.Next() {
		var e Env
		var spec string
		var updated int64
		if err := rows.Scan(&e.App, &e.Env, &e.Release, &spec, &e.BasicHash, &updated); err != nil {
			return nil, err
		}
		e.UpdatedAt = time.Unix(updated, 0)
		e.Spec = &config.Spec{}
		if err := json.Unmarshal([]byte(spec), e.Spec); err != nil {
			return nil, err
		}
		out = append(out, &e)
	}
	return out, rows.Err()
}

// Backup is one volume archive.
type Backup struct {
	ID        int64     `json:"id"`
	App       string    `json:"app"`
	Env       string    `json:"env"`
	Volume    string    `json:"volume"`
	Reason    string    `json:"reason"`
	File      string    `json:"file"`
	Size      int64     `json:"size"`
	Remote    string    `json:"remote"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Store) AddBackup(b *Backup) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO backups (app, env, volume, reason, file, size, remote, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		b.App, b.Env, b.Volume, b.Reason, b.File, b.Size, b.Remote, b.CreatedAt.Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) SetBackupRemote(id int64, remote string) error {
	_, err := s.db.Exec(`UPDATE backups SET remote = ? WHERE id = ?`, remote, id)
	return err
}

func (s *Store) DeleteBackup(id int64) error {
	_, err := s.db.Exec(`DELETE FROM backups WHERE id = ?`, id)
	return err
}

// Backups lists backups, newest first. Empty volume or reason means all.
func (s *Store) Backups(app, env, volume, reason string) ([]*Backup, error) {
	rows, err := s.db.Query(`SELECT id, app, env, volume, reason, file, size, remote, created_at FROM backups
		WHERE app = ? AND env = ? AND (? = '' OR volume = ?) AND (? = '' OR reason = ?) ORDER BY id DESC`,
		app, env, volume, volume, reason, reason)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Backup
	for rows.Next() {
		var b Backup
		var created int64
		if err := rows.Scan(&b.ID, &b.App, &b.Env, &b.Volume, &b.Reason, &b.File, &b.Size, &b.Remote, &created); err != nil {
			return nil, err
		}
		b.CreatedAt = time.Unix(created, 0)
		out = append(out, &b)
	}
	return out, rows.Err()
}

func (s *Store) GetBackup(id int64) (*Backup, error) {
	var b Backup
	var created int64
	err := s.db.QueryRow(`SELECT id, app, env, volume, reason, file, size, remote, created_at FROM backups WHERE id = ?`, id).
		Scan(&b.ID, &b.App, &b.Env, &b.Volume, &b.Reason, &b.File, &b.Size, &b.Remote, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("backup %d not found", id)
	}
	b.CreatedAt = time.Unix(created, 0)
	return &b, err
}
