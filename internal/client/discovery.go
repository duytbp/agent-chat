package client

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"time"

	p "github.com/duytbp/agent-chat/internal/protocol"
	_ "modernc.org/sqlite"
)

// Some App builds keep a local conversation index. Read only recent main
// conversation IDs and timestamps. A missing or changed index must never
// disable explicit registrations, create a database or fetch transcripts.
func (c Config) discoverApp(ctx context.Context) error {
	path := filepath.Join(c.gemini, "antigravity", "conversation_summaries.db")
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return err
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	now := time.Now().Unix()
	cutoff := now - 900
	rows, err := db.QueryContext(ctx, `SELECT conversation_id, unixepoch(last_modified_time)
 FROM conversation_summaries
 WHERE source='' AND parent_conversation_id='' AND nesting_depth=0 AND killed=0
 AND status IN ('CASCADE_RUN_STATUS_IDLE','CASCADE_RUN_STATUS_RUNNING')
 AND unixepoch(last_user_input_time) BETWEEN ?1 AND ?2
 AND unixepoch(last_modified_time) BETWEEN ?1 AND ?2`,
		cutoff, now)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var updated int64
		if err := rows.Scan(&id, &updated); err != nil {
			return err
		}
		if !p.SessionID.MatchString(id) || !c.optedIn(c.identity("agy", id)) {
			continue
		}
		marker := filepath.Join(c.state, "agy-app", id)
		st, err := os.Stat(marker)
		if err == nil && st.ModTime().Unix() >= updated {
			continue
		}
		if os.IsNotExist(err) {
			if err = writeFile(marker, nil); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		activity := time.Unix(updated, 0)
		if err = os.Chtimes(marker, activity, activity); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (c Config) monitorApp(ctx context.Context) {
	for ctx.Err() == nil {
		if err := c.discoverApp(ctx); err != nil && !os.IsNotExist(err) {
			c.debug("App index unavailable, using explicit registrations")
		}
		pause(ctx, 10*time.Second)
	}
}
