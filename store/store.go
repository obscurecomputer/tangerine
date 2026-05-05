package store

import (
	"database/sql"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct {
	db *sql.DB
}

// --- Models ---

type Channel struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	URL        string `json:"url"`
	GroupTitle string `json:"group_title"`
	Logo       string `json:"logo"`
}

type Schedule struct {
	ID              int    `json:"id"`
	ChannelID       int    `json:"channel_id"`
	ChannelName     string `json:"channel_name"`
	Name            string `json:"name"`
	CronExpr        string `json:"cron_expr"`
	DurationSeconds int    `json:"duration_seconds"`
	Enabled         bool   `json:"enabled"`
	CreatedAt       string `json:"created_at"`
}

type Recording struct {
	ID          int     `json:"id"`
	ScheduleID  *int    `json:"schedule_id"`
	ChannelID   int     `json:"channel_id"`
	ChannelName string  `json:"channel_name"`
	Name        string  `json:"name"`
	Filepath    string  `json:"filepath"`
	SizeBytes   int64   `json:"size_bytes"`
	StartedAt   string  `json:"started_at"`
	CompletedAt *string `json:"completed_at"`
	Status      string  `json:"status"` // recording | completed | failed
	StreamURL   string  `json:"stream_url"`
}

// --- Open / Init ---

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite doesn't like concurrent writers
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) migrate() error {
	_, err := s.db.Exec(`
		PRAGMA journal_mode=WAL;

		CREATE TABLE IF NOT EXISTS channels (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			name        TEXT    NOT NULL,
			url         TEXT    NOT NULL UNIQUE,
			group_title TEXT    NOT NULL DEFAULT '',
			logo        TEXT    NOT NULL DEFAULT '',
			updated_at  DATETIME DEFAULT CURRENT_TIMESTAMP
		);

		CREATE TABLE IF NOT EXISTS schedules (
			id               INTEGER PRIMARY KEY AUTOINCREMENT,
			channel_id       INTEGER NOT NULL REFERENCES channels(id),
			name             TEXT    NOT NULL,
			cron_expr        TEXT    NOT NULL,
			duration_seconds INTEGER NOT NULL DEFAULT 1800,
			enabled          INTEGER NOT NULL DEFAULT 1,
			created_at       DATETIME DEFAULT CURRENT_TIMESTAMP
		);

		CREATE TABLE IF NOT EXISTS recordings (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			schedule_id  INTEGER REFERENCES schedules(id),
			channel_id   INTEGER NOT NULL REFERENCES channels(id),
			name         TEXT    NOT NULL,
			filepath     TEXT    NOT NULL,
			size_bytes   INTEGER NOT NULL DEFAULT 0,
			started_at   DATETIME DEFAULT CURRENT_TIMESTAMP,
			completed_at DATETIME,
			status       TEXT NOT NULL DEFAULT 'recording'
		);
	`)
	return err
}

// --- Channels ---

func (s *Store) UpsertChannels(channels []Channel) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(`
		INSERT INTO channels (name, url, group_title, logo, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(url) DO UPDATE SET
			name=excluded.name,
			group_title=excluded.group_title,
			logo=excluded.logo,
			updated_at=excluded.updated_at
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	now := time.Now().UTC().Format(time.RFC3339)
	for _, ch := range channels {
		if _, err := stmt.Exec(ch.Name, ch.URL, ch.GroupTitle, ch.Logo, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) GetChannels() ([]Channel, error) {
	rows, err := s.db.Query(`SELECT id, name, url, group_title, logo FROM channels ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Channel{}
	for rows.Next() {
		var c Channel
		if err := rows.Scan(&c.ID, &c.Name, &c.URL, &c.GroupTitle, &c.Logo); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) GetChannel(id int) (*Channel, error) {
	var c Channel
	err := s.db.QueryRow(`SELECT id, name, url, group_title, logo FROM channels WHERE id=?`, id).
		Scan(&c.ID, &c.Name, &c.URL, &c.GroupTitle, &c.Logo)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// --- Schedules ---

func (s *Store) GetSchedules() ([]Schedule, error) {
	rows, err := s.db.Query(`
		SELECT s.id, s.channel_id, c.name, s.name, s.cron_expr, s.duration_seconds, s.enabled, s.created_at
		FROM schedules s JOIN channels c ON c.id = s.channel_id
		ORDER BY s.created_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Schedule{}
	for rows.Next() {
		var sc Schedule
		var enabled int
		if err := rows.Scan(&sc.ID, &sc.ChannelID, &sc.ChannelName, &sc.Name,
			&sc.CronExpr, &sc.DurationSeconds, &enabled, &sc.CreatedAt); err != nil {
			return nil, err
		}
		sc.Enabled = enabled == 1
		out = append(out, sc)
	}
	return out, rows.Err()
}

func (s *Store) CreateSchedule(sc Schedule) (int64, error) {
	enabled := 0
	if sc.Enabled {
		enabled = 1
	}
	res, err := s.db.Exec(`
		INSERT INTO schedules (channel_id, name, cron_expr, duration_seconds, enabled)
		VALUES (?, ?, ?, ?, ?)`,
		sc.ChannelID, sc.Name, sc.CronExpr, sc.DurationSeconds, enabled,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) UpdateSchedule(sc Schedule) error {
	enabled := 0
	if sc.Enabled {
		enabled = 1
	}
	_, err := s.db.Exec(`
		UPDATE schedules SET channel_id=?, name=?, cron_expr=?, duration_seconds=?, enabled=?
		WHERE id=?`,
		sc.ChannelID, sc.Name, sc.CronExpr, sc.DurationSeconds, enabled, sc.ID,
	)
	return err
}

func (s *Store) DeleteSchedule(id int) error {
	_, err := s.db.Exec(`DELETE FROM schedules WHERE id=?`, id)
	return err
}

// --- Recordings ---

func (s *Store) CreateRecording(r Recording) (int64, error) {
	res, err := s.db.Exec(`
		INSERT INTO recordings (schedule_id, channel_id, name, filepath, status)
		VALUES (?, ?, ?, ?, 'recording')`,
		r.ScheduleID, r.ChannelID, r.Name, r.Filepath,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) FinishRecording(id int64, status string, sizeBytes int64) error {
	_, err := s.db.Exec(`
		UPDATE recordings SET status=?, size_bytes=?, completed_at=CURRENT_TIMESTAMP
		WHERE id=?`, status, sizeBytes, id,
	)
	return err
}

func (s *Store) GetRecordings() ([]Recording, error) {
	rows, err := s.db.Query(`
		SELECT r.id, r.schedule_id, r.channel_id, c.name, r.name, r.filepath,
		       r.size_bytes, r.started_at, r.completed_at, r.status
		FROM recordings r JOIN channels c ON c.id = r.channel_id
		ORDER BY r.started_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Recording{}
	for rows.Next() {
		var r Recording
		if err := rows.Scan(&r.ID, &r.ScheduleID, &r.ChannelID, &r.ChannelName,
			&r.Name, &r.Filepath, &r.SizeBytes, &r.StartedAt, &r.CompletedAt, &r.Status); err != nil {
			return nil, err
		}
		r.StreamURL = fmt.Sprintf("/recordings/%d/stream", r.ID)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) GetRecording(id int) (*Recording, error) {
	var r Recording
	err := s.db.QueryRow(`
		SELECT r.id, r.schedule_id, r.channel_id, c.name, r.name, r.filepath,
		       r.size_bytes, r.started_at, r.completed_at, r.status
		FROM recordings r JOIN channels c ON c.id = r.channel_id
		WHERE r.id=?`, id).
		Scan(&r.ID, &r.ScheduleID, &r.ChannelID, &r.ChannelName,
			&r.Name, &r.Filepath, &r.SizeBytes, &r.StartedAt, &r.CompletedAt, &r.Status)
	if err != nil {
		return nil, err
	}
	r.StreamURL = fmt.Sprintf("/recordings/%d/stream", r.ID)
	return &r, nil
}

func (s *Store) DeleteRecording(id int) (*Recording, error) {
	r, err := s.GetRecording(id)
	if err != nil {
		return nil, err
	}
	_, err = s.db.Exec(`DELETE FROM recordings WHERE id=?`, id)
	return r, err
}
