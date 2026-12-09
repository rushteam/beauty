package llmcheckpoint

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/redis/go-redis/v9"
	"github.com/rushteam/beauty/contrib/llm/agent/workflow"
)

// ---- Redis:每个 run 一个 LIST,按保存顺序 RPUSH ----

func (s *RedisStore) workflowKey(runID string) (string, error) {
	safe, err := sanitizeRunID(runID)
	if err != nil {
		return "", err
	}
	return s.prefix + safe + ":workflow", nil
}

// SaveCheckpoint 实现 workflow.CheckpointStore。追加、裁剪与续期在一个事务里完成。
func (s *RedisStore) SaveCheckpoint(ctx context.Context, runID string, cp *workflow.Checkpoint) error {
	key, err := s.workflowKey(runID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	_, err = s.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.RPush(ctx, key, raw)
		if s.maxWF > 0 {
			p.LTrim(ctx, key, int64(-s.maxWF), -1)
		}
		if s.ttl > 0 {
			p.Expire(ctx, key, s.ttl)
		}
		return nil
	})
	return err
}

// LatestCheckpoint 实现 workflow.CheckpointStore。
func (s *RedisStore) LatestCheckpoint(ctx context.Context, runID string) (*workflow.Checkpoint, error) {
	key, err := s.workflowKey(runID)
	if err != nil {
		return nil, err
	}
	raw, err := s.rdb.LIndex(ctx, key, -1).Bytes()
	if err == redis.Nil {
		return nil, workflow.ErrNoCheckpoint
	}
	if err != nil {
		return nil, err
	}
	return decodeWorkflowCheckpoint(raw)
}

// ListCheckpoints 实现 workflow.CheckpointStore。
func (s *RedisStore) ListCheckpoints(ctx context.Context, runID string) ([]*workflow.Checkpoint, error) {
	key, err := s.workflowKey(runID)
	if err != nil {
		return nil, err
	}
	items, err := s.rdb.LRange(ctx, key, 0, -1).Result()
	if err != nil {
		return nil, err
	}
	out := make([]*workflow.Checkpoint, 0, len(items))
	for _, it := range items {
		cp, err := decodeWorkflowCheckpoint([]byte(it))
		if err != nil {
			return nil, err
		}
		out = append(out, cp)
	}
	return out, nil
}

// DeleteCheckpoints 实现 workflow.CheckpointStore。
func (s *RedisStore) DeleteCheckpoints(ctx context.Context, runID string) error {
	key, err := s.workflowKey(runID)
	if err != nil {
		return err
	}
	return s.rdb.Del(ctx, key).Err()
}

// ---- SQLite:workflow_checkpoints 表,seq 自增决定顺序 ----

// SaveCheckpoint 实现 workflow.CheckpointStore。
func (s *SQLiteStore) SaveCheckpoint(ctx context.Context, runID string, cp *workflow.Checkpoint) error {
	if runID == "" {
		return fmt.Errorf("llmcheckpoint: empty run id")
	}
	raw, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT INTO workflow_checkpoints(run_id, data) VALUES(?,?)`, runID, raw); err != nil {
		return err
	}
	if s.maxWF > 0 {
		if _, err := tx.ExecContext(ctx, `
DELETE FROM workflow_checkpoints WHERE run_id=? AND seq NOT IN (
  SELECT seq FROM workflow_checkpoints WHERE run_id=? ORDER BY seq DESC LIMIT ?
)`, runID, runID, s.maxWF); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LatestCheckpoint 实现 workflow.CheckpointStore。
func (s *SQLiteStore) LatestCheckpoint(ctx context.Context, runID string) (*workflow.Checkpoint, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT data FROM workflow_checkpoints WHERE run_id=? ORDER BY seq DESC LIMIT 1`, runID).Scan(&raw)
	if err == sql.ErrNoRows {
		return nil, workflow.ErrNoCheckpoint
	}
	if err != nil {
		return nil, err
	}
	return decodeWorkflowCheckpoint(raw)
}

// ListCheckpoints 实现 workflow.CheckpointStore。
func (s *SQLiteStore) ListCheckpoints(ctx context.Context, runID string) ([]*workflow.Checkpoint, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT data FROM workflow_checkpoints WHERE run_id=? ORDER BY seq`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*workflow.Checkpoint
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		cp, err := decodeWorkflowCheckpoint(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, cp)
	}
	return out, rows.Err()
}

// DeleteCheckpoints 实现 workflow.CheckpointStore。
func (s *SQLiteStore) DeleteCheckpoints(ctx context.Context, runID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM workflow_checkpoints WHERE run_id=?`, runID)
	return err
}

func decodeWorkflowCheckpoint(raw []byte) (*workflow.Checkpoint, error) {
	cp, err := workflow.DecodeCheckpoint(raw)
	if err != nil {
		return nil, fmt.Errorf("llmcheckpoint: decode workflow checkpoint: %w", err)
	}
	return cp, nil
}

var (
	_ workflow.CheckpointStore = (*RedisStore)(nil)
	_ workflow.CheckpointStore = (*SQLiteStore)(nil)
)
