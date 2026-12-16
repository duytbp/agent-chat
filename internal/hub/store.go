package hub

import (
	"database/sql"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	p "github.com/duytbp/agent-chat/internal/protocol"
	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

func openDB(path string) (*sql.DB, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000;" + schema); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func iso(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

type session struct {
	p.Identity
	last            int64
	ended           *int64
	queued, pending int
}

func (s session) String() string {
	return fmt.Sprintf("%s [@%s] on %s", s.Name, p.Short(s.Session), s.Machine)
}

func sessions(db *sql.DB, where string, args ...any) ([]session, error) {
	rows, err := db.Query(`SELECT id,name,machine,last_seen,ended_at,
 (SELECT count(*) FROM messages WHERE to_session=s.id AND acked_at IS NULL AND delivered_at IS NULL),
 (SELECT count(*) FROM messages WHERE to_session=s.id AND acked_at IS NULL AND delivered_at IS NOT NULL)
 FROM sessions s WHERE `+where+` ORDER BY machine,name,last_seen DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []session
	for rows.Next() {
		var s session
		if err := rows.Scan(&s.Session, &s.Name, &s.Machine, &s.last, &s.ended, &s.queued, &s.pending); err != nil {
			return nil, err
		}
		result = append(result, s)
	}
	return result, rows.Err()
}

var prefix = regexp.MustCompile(`^[0-9a-f-]{6,36}$`)

func resolve(db *sql.DB, to string) (session, string, error) {
	var results []session
	var err error
	byID := strings.HasPrefix(to, "@")
	if byID {
		id := strings.ToLower(to[1:])
		if !prefix.MatchString(id) {
			return session{}, "a session ID needs at least 6 hex characters", nil
		}
		results, err = sessions(db, "id LIKE ?", id+"%")
		if err != nil {
			return session{}, "", err
		}
		switch {
		case len(results) == 0:
			return session{}, "no session with ID " + id + "…", nil
		case len(results) > 1:
			return session{}, "more than one session ID starts with " + id + "; give more of it", nil
		case results[0].ended != nil:
			return session{}, results[0].String() + " has ended", nil
		}
	} else {
		results, err = sessions(db, "ended_at IS NULL AND name=?", to)
		if machine, name, ok := strings.Cut(to, "/"); err == nil && len(results) == 0 && ok {
			results, err = sessions(db, "ended_at IS NULL AND machine=? AND name=?", machine, name)
		}
		if err != nil {
			return session{}, "", err
		}
		if len(results) == 0 {
			return session{}, fmt.Sprintf("no live session named %q; run chat list", to), nil
		}
		if len(results) > 1 {
			names := make([]string, len(results))
			for i, s := range results {
				names[i] = s.String()
			}
			return session{}, fmt.Sprintf("%q matches %d sessions; pick one by ID: %s", to, len(results), strings.Join(names, "; ")), nil
		}
	}
	return results[0], "", nil
}

func seen(db *sql.DB, me p.Identity, revive bool) (bool, error) {
	var ended *int64
	err := db.QueryRow(`INSERT INTO sessions(id,name,machine,last_seen) VALUES (?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET name=excluded.name,machine=excluded.machine,last_seen=excluded.last_seen,
 ended_at=CASE WHEN ? THEN NULL ELSE ended_at END RETURNING ended_at`, me.Session, me.Name, me.Machine, time.Now().UnixMilli(), revive).Scan(&ended)
	return ended != nil, err
}

func ack(db *sql.DB, id string, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	args := []any{iso(time.Now()), id}
	for _, n := range ids {
		args = append(args, n)
	}
	_, err := db.Exec("UPDATE messages SET acked_at=? WHERE to_session=? AND acked_at IS NULL AND id IN (?"+strings.Repeat(",?", len(ids)-1)+")", args...)
	return err
}

// Unacknowledged rows remain eligible for redelivery, including after a hub restart.
func pickup(db *sql.DB, id string) (p.Batch, error) {
	var batch p.Batch
	rows, err := db.Query(`SELECT m.id,from_session,name,machine,re,body,sent_at,count(*) OVER()
 FROM messages m LEFT JOIN sessions s ON s.id=m.from_session
 WHERE to_session=? AND acked_at IS NULL ORDER BY m.id LIMIT ?`, id, p.MaxBatch)
	if err != nil {
		return batch, err
	}
	defer rows.Close()
	for rows.Next() {
		var m p.Message
		if err = rows.Scan(&m.ID, &m.From, &m.Name, &m.Machine, &m.Re, &m.Body, &m.Sent, &batch.More); err != nil {
			return batch, err
		}
		batch.Messages = append(batch.Messages, m)
	}
	if err = rows.Err(); err != nil || len(batch.Messages) == 0 {
		return batch, err
	}
	batch.More -= len(batch.Messages)
	_, err = db.Exec(`UPDATE messages SET delivered_at=? WHERE to_session=? AND id<=? AND delivered_at IS NULL AND acked_at IS NULL`, iso(time.Now()), id, batch.Messages[len(batch.Messages)-1].ID)
	return batch, err
}

// Close the mailbox and enqueue any return notices in the same transaction.
func closeMailbox(db *sql.DB, s session, reason string) (int64, []string, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	now := time.Now()
	if _, err = tx.Exec("UPDATE sessions SET ended_at=? WHERE id=?", now.UnixMilli(), s.Session); err != nil {
		return 0, nil, err
	}
	rows, err := tx.Query(`INSERT INTO messages(to_session,re,body,sent_at)
 SELECT from_session,id,'Message #'||id||' to '||?||' was not delivered: '||?||'.',?
 FROM messages WHERE to_session=? AND from_session<>? AND acked_at IS NULL ORDER BY id
 RETURNING to_session`, s.String(), reason, iso(now), s.Session, s.Session)
	if err != nil {
		return 0, nil, err
	}
	var notify []string
	for rows.Next() {
		var dest string
		if err = rows.Scan(&dest); err != nil {
			rows.Close()
			return 0, nil, err
		}
		notify = append(notify, dest)
	}
	if err = rows.Err(); err != nil {
		return 0, nil, err
	}
	result, err := tx.Exec("UPDATE messages SET acked_at=? WHERE to_session=? AND acked_at IS NULL", iso(now), s.Session)
	if err != nil {
		return 0, nil, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, nil, err
	}
	return count, notify, tx.Commit()
}

func receipt(db *sql.DB, id int64) (p.Receipt, error) {
	var r p.Receipt
	err := db.QueryRow(`SELECT id,sent_at,delivered_at,acked_at,CASE
 WHEN EXISTS(SELECT 1 FROM messages n WHERE n.from_session IS NULL AND n.re=m.id) THEN 'returned'
 WHEN acked_at IS NOT NULL THEN 'acknowledged'
 WHEN delivered_at IS NOT NULL THEN 'delivered' ELSE 'queued' END
 FROM messages m WHERE id=? AND from_session IS NOT NULL`, id).Scan(&r.ID, &r.Sent, &r.Delivered, &r.Resolved, &r.Status)
	return r, err
}

func diagnostics(db *sql.DB) (p.Diagnostics, error) {
	d := p.Diagnostics{Release: p.Version, Connections: []p.Stream{}}
	now := time.Now()
	err := db.QueryRow(`SELECT count(*) FILTER(WHERE sent_at>=?1),
 count(*) FILTER(WHERE sent_at>=?1 AND sent_at<?2 AND
 (delivered_at IS NULL OR julianday(delivered_at)-julianday(sent_at)>60.0/86400)),
 count(*) FILTER(WHERE acked_at IS NULL), min(sent_at) FILTER(WHERE acked_at IS NULL)
 FROM messages WHERE from_session IS NOT NULL`, iso(now.Add(-24*time.Hour)), iso(now.Add(-time.Minute))).Scan(&d.Sent, &d.Delayed, &d.Outstanding, &d.Oldest)
	return d, err
}
