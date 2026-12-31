package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/lllypuk/artel/internal/domain"
)

func resultReplay(ctx context.Context, tx *sql.Tx, m Mutation, legacyOnly bool) (Result, bool, error) {
	var method, path, hash string
	var result Result
	err := tx.QueryRowContext(ctx, "SELECT method,path,payload_hash,status,body FROM mutation_receipts WHERE key=?", m.Key).Scan(&method, &path, &hash, &result.Status, &result.Body)
	if errors.Is(err, sql.ErrNoRows) {
		return Result{}, false, nil
	}
	if err != nil {
		return Result{}, false, err
	}
	if method != m.Method || path != m.Path {
		return Result{}, false, domain.Conflict("idempotency key reused for a different request")
	}
	if legacyOnly {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(result.Body, &fields); err != nil {
			return Result{}, false, err
		}
		if _, current := fields["evidence_consistent"]; current {
			return Result{}, false, nil
		}
	}
	if hash != m.Hash {
		return Result{}, false, domain.Conflict("idempotency key reused for a different request")
	}
	if result.Status == 0 {
		return Result{}, false, domain.Conflict("operation with this idempotency key is already in progress")
	}
	return result, true, nil
}

func resultReceipt(ctx context.Context, tx *sql.Tx, m Mutation, result Result) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO mutation_receipts(key,method,path,payload_hash,status,body) VALUES(?,?,?,?,?,?)",
		m.Key, m.Method, m.Path, m.Hash, result.Status, result.Body)
	return err
}

// MutationReceiptStatus is the read-only verification view of one durable
// idempotency receipt in mutation_receipts (without exposing raw body payloads).
type MutationReceiptStatus struct {
	Key    string `json:"key"`
	Found  bool   `json:"found"`
	Method string `json:"method,omitempty"`
	Path   string `json:"path,omitempty"`
	Status int    `json:"status,omitempty"`
}

// LookupMutationReceiptStatus checks in read-only mode whether an idempotent
// mutation receipt for key has already been committed.
func (s *Store) LookupMutationReceiptStatus(ctx context.Context, key string) (MutationReceiptStatus, error) {
	if !observerUUID(key) {
		return MutationReceiptStatus{}, domain.Invalid("canonical receipt UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return MutationReceiptStatus{}, err
	}
	defer func() { _ = tx.Rollback() }()
	out := MutationReceiptStatus{Key: key}
	var method, path string
	var status int
	err = tx.QueryRowContext(ctx, "SELECT method,path,status FROM mutation_receipts WHERE key=?", key).Scan(&method, &path, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return out, tx.Commit()
	}
	if err != nil {
		return MutationReceiptStatus{}, err
	}
	out.Found = true
	out.Method = method
	out.Path = path
	out.Status = status
	return out, tx.Commit()
}

// resultReceiptWithClaim writes the mutation receipt and, for claim-scoped
// request mutations, its v38 claim link in the same transaction.
func resultReceiptWithClaim(ctx context.Context, tx *sql.Tx, m Mutation, result Result, target RequestTarget) error {
	if err := resultReceipt(ctx, tx, m, result); err != nil {
		return err
	}
	return recordACPClaimReceiptTx(ctx, tx, target, m.Key)
}

func resultResponse(status int, value any) (Result, error) {
	data, err := json.Marshal(value)
	return Result{Status: status, Body: data}, err
}
