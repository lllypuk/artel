package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

type flowSnapshotToken struct {
	ProjectID   string `json:"p"`
	From        string `json:"f"`
	To          string `json:"t,omitempty"`
	Bucket      string `json:"b"`
	AsOf        string `json:"a"`
	Fingerprint string `json:"h"`
}

type flowCursorToken struct {
	Project  string `json:"p"`
	Snapshot string `json:"s"`
	List     string `json:"l"`
	Time     string `json:"t"`
	ID       string `json:"id"`
}

type loadedFlowUnit struct {
	ID                      string
	ProjectID               string
	Boundary                domain.FlowBoundary
	TargetBranch            string
	ArrivedAt               time.Time
	CommittedAt             *time.Time
	CurrentAttemptSeq       int
	CurrentRequestID        string
	Outcome                 domain.FlowOutcome
	DeliverySource          domain.FlowDeliverySource
	DeliveredAt             *time.Time
	DeliveredRecordedAt     *time.Time
	DeliveredRequestID      *string
	DeliveredRevision       string
	DeliveredTargetBranch   string
	DeliveredTargetRevision string
	CancelledAt             *time.Time
	CancelledRequestID      *string
	UpdatedAt               string
}

type loadedFlowAttempt struct {
	UnitID            string
	AttemptSeq        int
	RequestID         string
	PreviousRequestID *string
	LinkedAt          time.Time
}

type loadedFlowCheck struct {
	domain.FlowCheck
	StartedAtTime  time.Time
	FinishedAtTime *time.Time
}

type loadedPlanEvent struct {
	Kind     string
	At       time.Time
	SubOrder int
	Active   bool
}

type flowProjectDataset struct {
	project              loadedProject
	timezone             string
	loc                  *time.Location
	units                []loadedFlowUnit
	unitByID             map[string]loadedFlowUnit
	attempts             map[string][]loadedFlowAttempt             // keyed by unitID
	attemptByRQ          map[string]loadedFlowAttempt               // keyed by requestID
	checksByReq          map[string][]loadedFlowCheck               // keyed by requestID
	planEvents           map[string][]loadedPlanEvent               // keyed by requestID
	reviewPauses         map[string][]loadedFlowReviewPause         // keyed by requestID
	repeatStops          map[string][]loadedFlowRepeatStop          // keyed by requestID
	candidateReadyEvents map[string][]loadedFlowCandidateReadyEvent // keyed by requestID
	metrics              metricsDataset
	fingerprint          string
}

type waitIntervalBundle struct {
	decisions      []timeInterval
	blocks         []timeInterval
	reviewQueue    []timeInterval
	reviewRun      []timeInterval
	internalChecks []timeInterval
	extChecks      []timeInterval
	deliveryWait   []timeInterval
	activeACP      []timeInterval
	human          []timeInterval
	initiator      []timeInterval
	unknownResp    []timeInterval
	unknownCount   int
}

func (b *waitIntervalBundle) append(other waitIntervalBundle) {
	b.decisions = append(b.decisions, other.decisions...)
	b.blocks = append(b.blocks, other.blocks...)
	b.reviewQueue = append(b.reviewQueue, other.reviewQueue...)
	b.reviewRun = append(b.reviewRun, other.reviewRun...)
	b.internalChecks = append(b.internalChecks, other.internalChecks...)
	b.extChecks = append(b.extChecks, other.extChecks...)
	b.deliveryWait = append(b.deliveryWait, other.deliveryWait...)
	b.activeACP = append(b.activeACP, other.activeACP...)
	b.human = append(b.human, other.human...)
	b.initiator = append(b.initiator, other.initiator...)
	b.unknownResp = append(b.unknownResp, other.unknownResp...)
	b.unknownCount += other.unknownCount
}

func (b waitIntervalBundle) breakdown() FlowWaitsBreakdown {
	checksAll := make([]timeInterval, 0, len(b.reviewQueue)+len(b.reviewRun)+len(b.internalChecks)+len(b.extChecks))
	checksAll = append(checksAll, b.reviewQueue...)
	checksAll = append(checksAll, b.reviewRun...)
	checksAll = append(checksAll, b.internalChecks...)
	checksAll = append(checksAll, b.extChecks...)

	decMS := unionDurationMS(b.decisions)
	blockMS := unionDurationMS(b.blocks)
	revQMS := unionDurationMS(b.reviewQueue)
	revRunMS := unionDurationMS(b.reviewRun)
	accChkMS := unionDurationMS(b.internalChecks)
	extChkMS := unionDurationMS(b.extChecks)
	chkMS := unionDurationMS(checksAll)
	delivMS := unionDurationMS(b.deliveryWait)
	acpMS := unionDurationMS(b.activeACP)

	decAndChk := append(append([]timeInterval(nil), b.decisions...), checksAll...)
	decChkComb := unionDurationMS(decAndChk)
	decChkOverlap := max(int64(0), decMS+chkMS-decChkComb)

	allWaits := make([]timeInterval, 0, len(b.decisions)+len(b.blocks)+len(checksAll)+len(b.deliveryWait))
	allWaits = append(allWaits, b.decisions...)
	allWaits = append(allWaits, b.blocks...)
	allWaits = append(allWaits, checksAll...)
	allWaits = append(allWaits, b.deliveryWait...)
	allComb := unionDurationMS(allWaits)
	allOverlap := max(int64(0), decMS+blockMS+chkMS+delivMS-allComb)

	checksOutside := unionDurationMS(subtractIntervals(checksAll, b.activeACP))
	checksDuring := max(int64(0), chkMS-checksOutside)

	return FlowWaitsBreakdown{
		DecisionWaitMS:             decMS,
		BlockWaitMS:                blockMS,
		ReviewQueueWaitMS:          revQMS,
		ReviewRunWaitMS:            revRunMS,
		AcceptanceChecksWaitMS:     accChkMS,
		ExternalChecksWaitMS:       extChkMS,
		CheckWaitMS:                chkMS,
		DeliveryWaitMS:             delivMS,
		ActiveACPMS:                acpMS,
		DecisionAndCheckCombinedMS: decChkComb,
		DecisionAndCheckOverlapMS:  decChkOverlap,
		AllWaitsCombinedMS:         allComb,
		AllWaitsOverlapMS:          allOverlap,
		ChecksDuringActiveACPMS:    checksDuring,
		ChecksOutsideActiveACPMS:   checksOutside,
		HumanResponderWaitMS:       unionDurationMS(b.human),
		InitiatorResponderWaitMS:   unionDurationMS(b.initiator),
		UnknownResponderWaitMS:     unionDurationMS(b.unknownResp),
		UnknownIntervals:           b.unknownCount,
	}
}

// ProjectFlowMetrics computes flow throughput, lead times, WIP, waits,
// autonomy, and optional paginated list/unit drill-down in one read-only
// SQLite snapshot transaction.
func (s *Store) ProjectFlowMetrics(ctx context.Context, q ProjectFlowMetricsQuery) (ProjectFlowMetricsReport, error) {
	if err := validateProjectFlowQuery(q); err != nil {
		return ProjectFlowMetricsReport{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ProjectFlowMetricsReport{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// Establish the consistent snapshot observation time AFTER the read-only
	// transaction has opened its SQLite snapshot.
	asOf := q.AsOf
	if asOf.IsZero() {
		asOf = s.acpNow().UTC()
	} else {
		asOf = asOf.UTC()
	}

	ds, err := loadFlowProjectDatasetTx(ctx, tx, q.ProjectID)
	if err != nil {
		return ProjectFlowMetricsReport{}, err
	}
	bucket, w, snapToken, err := resolveFlowWindowAndSnapshot(q, ds, asOf, s.flowSnapshotKey)
	if err != nil {
		return ProjectFlowMetricsReport{}, err
	}
	report, err := buildProjectFlowReport(ds, q, bucket, w, snapToken)
	if err != nil {
		return ProjectFlowMetricsReport{}, err
	}
	return report, tx.Commit()
}

func validateProjectFlowQuery(q ProjectFlowMetricsQuery) error {
	if !observerUUID(q.ProjectID) {
		return domain.Invalid("canonical project UUID required")
	}
	if q.Bucket != "" && q.Bucket != FlowBucketDay && q.Bucket != FlowBucketWeek {
		return domain.Invalid("bucket must be day or week")
	}
	if q.List != "" && !validFlowListKind(q.List) {
		return domain.Invalid("invalid list filter")
	}
	if q.UnitID != "" && !observerUUID(q.UnitID) {
		return domain.Invalid("canonical unit UUID required")
	}
	if q.List != "" && q.UnitID != "" {
		return domain.Invalid("list and unit cannot be requested simultaneously")
	}
	if q.After != "" && q.List == "" {
		return domain.Invalid("after cursor requires list filter")
	}
	if q.After != "" && q.SnapshotID == "" {
		return domain.Invalid("after cursor requires snapshot_id")
	}
	if q.Limit < 0 || q.Limit > MaxFlowPageLimit {
		return domain.Invalid("limit must be between 1 and 100")
	}
	if q.From != nil && q.To != nil && !q.To.After(*q.From) {
		return domain.Invalid("period end must be after start")
	}
	return nil
}

func validFlowListKind(kind string) bool {
	switch kind {
	case FlowListDelivered, FlowListWIP, FlowListIncoming, FlowListAwaitingDelivery, FlowListCancelled, FlowListUnlinked, FlowListAll:
		return true
	default:
		return false
	}
}

func resolveFlowWindowAndSnapshot(q ProjectFlowMetricsQuery, ds flowProjectDataset, serverAsOf time.Time, macKey []byte) (string, resolvedWindow, string, error) {
	bucket := q.Bucket
	if bucket == "" {
		bucket = FlowBucketDay
	}
	if q.SnapshotID != "" {
		tok, err := decodeFlowSnapshotToken(q.SnapshotID, macKey)
		if err != nil {
			return "", resolvedWindow{}, "", domain.Invalid("invalid snapshot_id")
		}
		if tok.ProjectID != q.ProjectID || (q.Bucket != "" && tok.Bucket != q.Bucket) {
			return "", resolvedWindow{}, "", domain.Invalid("snapshot_id does not match project or bucket")
		}
		if tok.Fingerprint != ds.fingerprint {
			return "", resolvedWindow{}, "", &domain.Error{Code: "stale_snapshot", Message: "flow snapshot is stale; reload summary"}
		}
		return resolveWindowFromSnapshot(q, tok, serverAsOf, ds.loc, macKey)
	}

	w, err := resolveDefaultOrExplicitFlowWindow(q.From, q.To, serverAsOf, ds.loc)
	if err != nil {
		return "", resolvedWindow{}, "", err
	}
	tok := flowSnapshotToken{
		ProjectID:   q.ProjectID,
		From:        w.from.Format(time.RFC3339Nano),
		Bucket:      bucket,
		AsOf:        w.asOf.Format(time.RFC3339Nano),
		Fingerprint: ds.fingerprint,
	}
	if w.to != nil {
		tok.To = w.to.Format(time.RFC3339Nano)
	}
	encoded, err := encodeFlowSnapshotToken(tok, macKey)
	if err != nil {
		return "", resolvedWindow{}, "", err
	}
	return bucket, w, encoded, nil
}

func resolveWindowFromSnapshot(q ProjectFlowMetricsQuery, tok flowSnapshotToken, serverAsOf time.Time, loc *time.Location, macKey []byte) (string, resolvedWindow, string, error) {
	snapFrom, err := parseRequiredRFC3339(tok.From)
	if err != nil {
		return "", resolvedWindow{}, "", domain.Invalid("invalid snapshot_id")
	}
	var snapTo *time.Time
	if tok.To != "" {
		t, err := parseRequiredRFC3339(tok.To)
		if err != nil {
			return "", resolvedWindow{}, "", domain.Invalid("invalid snapshot_id")
		}
		snapTo = &t
	}
	snapAsOf, err := parseRequiredRFC3339(tok.AsOf)
	if err != nil || snapAsOf.After(serverAsOf) {
		return "", resolvedWindow{}, "", domain.Invalid("invalid snapshot_id")
	}
	if q.From != nil && !q.From.UTC().Equal(snapFrom) {
		return "", resolvedWindow{}, "", domain.Invalid("snapshot_id does not match from timestamp")
	}
	if q.To != nil && (snapTo == nil || !q.To.UTC().Equal(*snapTo)) {
		return "", resolvedWindow{}, "", domain.Invalid("snapshot_id does not match to timestamp")
	}
	w, err := resolveDefaultOrExplicitFlowWindow(&snapFrom, snapTo, snapAsOf, loc)
	if err != nil {
		return "", resolvedWindow{}, "", err
	}
	encoded, err := encodeFlowSnapshotToken(tok, macKey)
	if err != nil {
		return "", resolvedWindow{}, "", err
	}
	return tok.Bucket, w, encoded, nil
}

func resolveDefaultOrExplicitFlowWindow(from, to *time.Time, asOf time.Time, loc *time.Location) (resolvedWindow, error) {
	var f, t *time.Time
	if from != nil {
		u := from.UTC()
		f = &u
	}
	if to != nil {
		u := to.UTC()
		t = &u
	}
	if f == nil {
		anchor := asOf.In(loc)
		if t != nil && t.Before(asOf) {
			anchor = t.In(loc)
		}
		anchorCivil := time.Date(anchor.Year(), anchor.Month(), anchor.Day(), 0, 0, 0, 0, time.UTC)
		startCivil := anchorCivil.AddDate(0, 0, -(DefaultFlowWindowDays - 1))
		startLocal, ok := resolveCivilDateStart(startCivil.Year(), startCivil.Month(), startCivil.Day(), loc)
		if !ok {
			_, startLocal = nextValidCivilStart(startCivil, 1, loc, startCivil.Add(-48*time.Hour))
		}
		defaultFrom := startLocal.UTC()
		if t != nil && !t.After(defaultFrom) {
			earlierCivil := anchorCivil.AddDate(0, 0, -DefaultFlowWindowDays)
			earlierLocal, ok := resolveCivilDateStart(earlierCivil.Year(), earlierCivil.Month(), earlierCivil.Day(), loc)
			if !ok {
				_, earlierLocal = nextValidCivilStart(earlierCivil, 1, loc, earlierCivil.Add(-48*time.Hour))
			}
			defaultFrom = earlierLocal.UTC()
		}
		f = &defaultFrom
	}
	w := resolveWindow(MetricsPeriod{From: f, To: t, AsOf: asOf})
	if w.from.After(w.endAt) {
		return resolvedWindow{}, domain.Invalid("period start cannot be after observation time")
	}
	fromLocal := w.from.In(loc)
	maxCivil := time.Date(fromLocal.Year(), fromLocal.Month(), fromLocal.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, MaxFlowWindowDays)
	maxEnd := resolveCivilWallClock(maxCivil.Year(), maxCivil.Month(), maxCivil.Day(),
		fromLocal.Hour(), fromLocal.Minute(), fromLocal.Second(), fromLocal.Nanosecond(), loc).UTC()
	if w.endAt.After(maxEnd) {
		return resolvedWindow{}, domain.Invalid("period cannot exceed 366 calendar days")
	}
	return w, nil
}

func resolveCivilWallClock(y int, m time.Month, d, hour, min, sec, nsec int, loc *time.Location) time.Time {
	dayStart, ok := resolveCivilDateStart(y, m, d, loc)
	if !ok {
		_, dayStart = nextValidCivilStart(time.Date(y, m, d, 0, 0, 0, 0, time.UTC), 1, loc, time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Add(-48*time.Hour))
		return dayStart
	}
	if hour == 0 && min == 0 && sec == 0 && nsec == 0 {
		return dayStart
	}
	cand := time.Date(y, m, d, hour, min, sec, nsec, loc)
	if cand.Year() == y && cand.Month() == m && cand.Day() == d &&
		(cand.Hour() > hour || (cand.Hour() == hour && cand.Minute() >= min)) {
		return cand
	}
	// Requested local wall time fell inside a spring-forward gap: advance to the
	// earliest valid instant at or after the skipped wall clock (including when
	// the skipped hour is the final hour of the day, e.g. America/Nuuk).
	probe := dayStart
	for probe.Year() == y && probe.Month() == m && probe.Day() == d {
		if probe.Hour() > hour || (probe.Hour() == hour && probe.Minute() >= min) {
			return probe
		}
		probe = probe.Add(time.Minute)
	}
	return probe
}

func encodeFlowSnapshotToken(tok flowSnapshotToken, macKey []byte) (string, error) {
	raw, err := json.Marshal(tok)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, macKey)
	_, _ = mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + sig, nil
}

func decodeFlowSnapshotToken(raw string, macKey []byte) (flowSnapshotToken, error) {
	payload, sigB64, ok := strings.Cut(raw, ".")
	if !ok || payload == "" || sigB64 == "" {
		return flowSnapshotToken{}, errors.New("malformed snapshot")
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return flowSnapshotToken{}, errors.New("malformed snapshot signature")
	}
	mac := hmac.New(sha256.New, macKey)
	_, _ = mac.Write([]byte(payload))
	if !hmac.Equal(gotSig, mac.Sum(nil)) {
		return flowSnapshotToken{}, errors.New("invalid snapshot signature")
	}
	data, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return flowSnapshotToken{}, err
	}
	var tok flowSnapshotToken
	if err := json.Unmarshal(data, &tok); err != nil {
		return flowSnapshotToken{}, err
	}
	if !observerUUID(tok.ProjectID) || (tok.Bucket != FlowBucketDay && tok.Bucket != FlowBucketWeek) || len(tok.Fingerprint) != 64 {
		return flowSnapshotToken{}, errors.New("malformed snapshot")
	}
	return tok, nil
}

func encodeFlowCursor(cur flowCursorToken) (string, error) {
	raw, err := json.Marshal(cur)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodeFlowCursor(raw, expectedProject, expectedSnapshot, expectedList string) (flowCursorToken, time.Time, error) {
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return flowCursorToken{}, time.Time{}, domain.Invalid("invalid after cursor")
	}
	var cur flowCursorToken
	if err := json.Unmarshal(data, &cur); err != nil {
		return flowCursorToken{}, time.Time{}, domain.Invalid("invalid after cursor")
	}
	if cur.Project != expectedProject || cur.Snapshot != expectedSnapshot || cur.List != expectedList || cur.Time == "" || !observerUUID(cur.ID) {
		return flowCursorToken{}, time.Time{}, domain.Invalid("after cursor does not match project, snapshot, or list query")
	}
	ts, err := parseRequiredRFC3339(cur.Time)
	if err != nil {
		return flowCursorToken{}, time.Time{}, domain.Invalid("invalid after cursor timestamp")
	}
	return cur, ts, nil
}

func loadFlowProjectDatasetTx(ctx context.Context, tx *sql.Tx, projectID string) (flowProjectDataset, error) {
	mds, err := loadMetricsDataset(ctx, tx, projectID, "")
	if err != nil {
		return flowProjectDataset{}, err
	}
	proj := mds.projects[projectID]
	tz := "UTC"
	var storedTZ string
	err = tx.QueryRowContext(ctx, "SELECT timezone FROM flow_project_calendars WHERE project_id=?", projectID).Scan(&storedTZ)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return flowProjectDataset{}, err
	}
	if err == nil && storedTZ != "" {
		tz = storedTZ
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return flowProjectDataset{}, fmt.Errorf("load project timezone %q: %w", tz, err)
	}

	units, unitByID, err := loadFlowUnitsForProjectTx(ctx, tx, projectID)
	if err != nil {
		return flowProjectDataset{}, err
	}
	attempts, attemptByRQ, err := loadFlowAttemptsForProjectTx(ctx, tx, projectID)
	if err != nil {
		return flowProjectDataset{}, err
	}
	checksByReq, err := loadFlowChecksForProjectTx(ctx, tx, projectID)
	if err != nil {
		return flowProjectDataset{}, err
	}
	planEvents, err := loadFlowPlanEventsTx(ctx, tx, projectID)
	if err != nil {
		return flowProjectDataset{}, err
	}
	reviewPauses, err := loadFlowReviewPausesTx(ctx, tx, projectID)
	if err != nil {
		return flowProjectDataset{}, err
	}
	repeatStops, err := loadFlowRepeatStopsTx(ctx, tx, projectID)
	if err != nil {
		return flowProjectDataset{}, err
	}
	candidateReadyEvents, err := loadFlowCandidateReadyEventsTx(ctx, tx, projectID)
	if err != nil {
		return flowProjectDataset{}, err
	}

	ds := flowProjectDataset{
		project:              proj,
		timezone:             tz,
		loc:                  loc,
		units:                units,
		unitByID:             unitByID,
		attempts:             attempts,
		attemptByRQ:          attemptByRQ,
		checksByReq:          checksByReq,
		planEvents:           planEvents,
		reviewPauses:         reviewPauses,
		repeatStops:          repeatStops,
		candidateReadyEvents: candidateReadyEvents,
		metrics:              mds,
	}
	ds.fingerprint = computeFlowFingerprint(ds)
	return ds, nil
}

func loadFlowUnitsForProjectTx(ctx context.Context, tx *sql.Tx, projectID string) ([]loadedFlowUnit, map[string]loadedFlowUnit, error) {
	rows, err := tx.QueryContext(ctx, `SELECT
		id, project_id, boundary, target_branch, arrived_at, committed_at,
		current_attempt_seq, current_request_id, outcome, delivery_source,
		delivered_at, delivered_recorded_at, delivered_request_id,
		delivered_revision, delivered_target_branch, delivered_target_revision,
		cancelled_at, cancelled_request_id, updated_at
	FROM flow_units WHERE project_id=? ORDER BY arrived_at ASC, id ASC`, projectID)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var units []loadedFlowUnit
	byID := make(map[string]loadedFlowUnit)
	for rows.Next() {
		u, err := scanLoadedFlowUnit(rows)
		if err != nil {
			return nil, nil, err
		}
		units = append(units, u)
		byID[u.ID] = u
	}
	return units, byID, rows.Err()
}

func scanLoadedFlowUnit(row rowScanner) (loadedFlowUnit, error) {
	var u loadedFlowUnit
	var boundary, outcome, source, arrivedRaw string
	var committedRaw, delivRaw, delivRecRaw, delivReq, cancelRaw, cancelReq sql.NullString
	if err := row.Scan(
		&u.ID, &u.ProjectID, &boundary, &u.TargetBranch, &arrivedRaw, &committedRaw,
		&u.CurrentAttemptSeq, &u.CurrentRequestID, &outcome, &source,
		&delivRaw, &delivRecRaw, &delivReq,
		&u.DeliveredRevision, &u.DeliveredTargetBranch, &u.DeliveredTargetRevision,
		&cancelRaw, &cancelReq, &u.UpdatedAt,
	); err != nil {
		return loadedFlowUnit{}, err
	}
	arrived, err := parseRequiredRFC3339(arrivedRaw)
	if err != nil {
		return loadedFlowUnit{}, err
	}
	u.ArrivedAt = arrived
	u.Boundary = domain.FlowBoundary(boundary)
	u.Outcome = domain.FlowOutcome(outcome)
	u.DeliverySource = domain.FlowDeliverySource(source)
	if u.CommittedAt, err = parseNullRFC3339(committedRaw); err != nil {
		return loadedFlowUnit{}, err
	}
	if u.DeliveredAt, err = parseNullRFC3339(delivRaw); err != nil {
		return loadedFlowUnit{}, err
	}
	if u.DeliveredRecordedAt, err = parseNullRFC3339(delivRecRaw); err != nil {
		return loadedFlowUnit{}, err
	}
	u.DeliveredRequestID = nullableStringPtr(delivReq)
	if u.CancelledAt, err = parseNullRFC3339(cancelRaw); err != nil {
		return loadedFlowUnit{}, err
	}
	u.CancelledRequestID = nullableStringPtr(cancelReq)
	return u, nil
}

func loadFlowAttemptsForProjectTx(ctx context.Context, tx *sql.Tx, projectID string) (map[string][]loadedFlowAttempt, map[string]loadedFlowAttempt, error) {
	rows, err := tx.QueryContext(ctx, `SELECT a.unit_id, a.attempt_seq, a.request_id, a.previous_request_id, a.linked_at
		FROM flow_attempts a JOIN flow_units u ON u.id=a.unit_id
		WHERE u.project_id=? ORDER BY a.unit_id ASC, a.attempt_seq ASC`, projectID)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	byUnit := make(map[string][]loadedFlowAttempt)
	byReq := make(map[string]loadedFlowAttempt)
	for rows.Next() {
		var a loadedFlowAttempt
		var prev sql.NullString
		var linkedRaw string
		if err := rows.Scan(&a.UnitID, &a.AttemptSeq, &a.RequestID, &prev, &linkedRaw); err != nil {
			return nil, nil, err
		}
		ts, err := parseRequiredRFC3339(linkedRaw)
		if err != nil {
			return nil, nil, err
		}
		a.LinkedAt = ts
		a.PreviousRequestID = nullableStringPtr(prev)
		byUnit[a.UnitID] = append(byUnit[a.UnitID], a)
		byReq[a.RequestID] = a
	}
	return byUnit, byReq, rows.Err()
}

func loadFlowPlanEventsTx(ctx context.Context, tx *sql.Tx, projectID string) (map[string][]loadedPlanEvent, error) {
	out := make(map[string][]loadedPlanEvent)
	if err := appendFlowPlanLifecycleEventsTx(ctx, tx, projectID, out); err != nil {
		return nil, err
	}
	if err := appendFlowResearchAttemptEventsTx(ctx, tx, projectID, out); err != nil {
		return nil, err
	}
	for reqID := range out {
		slices.SortStableFunc(out[reqID], func(a, b loadedPlanEvent) int {
			if c := a.At.Compare(b.At); c != 0 {
				return c
			}
			return a.SubOrder - b.SubOrder
		})
	}
	return out, nil
}

func appendFlowPlanLifecycleEventsTx(ctx context.Context, tx *sql.Tx, projectID string, out map[string][]loadedPlanEvent) error {
	hasEvents, err := hasTable(ctx, tx, "request_events")
	if err != nil || !hasEvents {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT request_id, kind, occurred_at
		FROM request_events
		WHERE project_id=? AND kind IN ('plan_proposal_ready','plan_approved','plan_revision_requested','plan_rejected','plan_research_blocked')
		ORDER BY seq ASC`, projectID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var reqID, kind, rawTS string
		if err := rows.Scan(&reqID, &kind, &rawTS); err != nil {
			return err
		}
		ts, err := parseRequiredRFC3339(rawTS)
		if err != nil {
			return err
		}
		out[reqID] = append(out[reqID], loadedPlanEvent{Kind: kind, At: ts, SubOrder: 1})
	}
	return rows.Err()
}

func appendFlowResearchAttemptEventsTx(ctx context.Context, tx *sql.Tx, projectID string, out map[string][]loadedPlanEvent) error {
	hasAtt, err := hasTable(ctx, tx, "request_research_attempts")
	if err != nil || !hasAtt {
		return err
	}
	hasBG, err := hasTable(ctx, tx, "background_operations")
	if err != nil || !hasBG {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT ra.request_id, bo.created_at, ra.active
		FROM request_research_attempts ra
		JOIN background_operations bo ON bo.id=ra.operation_id
		WHERE ra.project_id=? AND bo.kind=?
		ORDER BY bo.rowid ASC`, projectID, string(domain.BackgroundOperationRequestResearch))
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var reqID, rawTS string
		var active int
		if err := rows.Scan(&reqID, &rawTS, &active); err != nil {
			return err
		}
		ts, err := parseRequiredRFC3339(rawTS)
		if err != nil {
			return err
		}
		sub := 0
		if active != 0 {
			sub = 2
		}
		out[reqID] = append(out[reqID], loadedPlanEvent{Kind: "plan_research_queued", At: ts, SubOrder: sub, Active: active != 0})
	}
	return rows.Err()
}

func loadFlowChecksForProjectTx(ctx context.Context, tx *sql.Tx, projectID string) (map[string][]loadedFlowCheck, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,project_id,unit_id,request_id,kind,attempt,base_revision,head_revision,started_at,finished_at,outcome
		FROM flow_checks WHERE project_id=? ORDER BY request_id ASC, started_at ASC, id ASC`, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string][]loadedFlowCheck)
	for rows.Next() {
		c, err := scanFlowCheck(rows)
		if err != nil {
			return nil, err
		}
		st, err := parseRequiredRFC3339(c.StartedAt)
		if err != nil {
			return nil, err
		}
		var ft *time.Time
		if c.FinishedAt != nil {
			t, err := parseRequiredRFC3339(*c.FinishedAt)
			if err != nil {
				return nil, err
			}
			ft = &t
		}
		out[c.RequestID] = append(out[c.RequestID], loadedFlowCheck{
			FlowCheck:      c,
			StartedAtTime:  st,
			FinishedAtTime: ft,
		})
	}
	return out, rows.Err()
}

func computeFlowFingerprint(ds flowProjectDataset) string {
	h := sha256.New()
	writeLine := func(parts ...string) {
		for _, p := range parts {
			_, _ = h.Write([]byte(p))
			_, _ = h.Write([]byte{0})
		}
		_, _ = h.Write([]byte{'\n'})
	}
	writeLine("proj", ds.project.ID, strconv.FormatBool(ds.project.Archived), ds.timezone)
	for _, u := range ds.units {
		writeLine("u", u.ID, string(u.Boundary), u.TargetBranch, u.UpdatedAt, string(u.Outcome),
			string(u.DeliverySource), formatFlowOptTime(u.CommittedAt), formatFlowOptTime(u.DeliveredAt),
			formatFlowOptTime(u.DeliveredRecordedAt), formatFlowOptTime(u.CancelledAt), u.CurrentRequestID,
			strconv.Itoa(u.CurrentAttemptSeq))
		for _, a := range ds.attempts[u.ID] {
			writeLine("a", a.UnitID, strconv.Itoa(a.AttemptSeq), a.RequestID, a.LinkedAt.Format(time.RFC3339Nano))
		}
	}
	for _, r := range ds.metrics.requests {
		writeFlowRequestFingerprint(writeLine, ds, r)
	}
	for _, t := range ds.metrics.turns {
		writeLine("t", t.ClaimID, t.Status, t.ClaimedAt.Format(time.RFC3339Nano), formatFlowOptTime(t.EndedAt), formatFlowOptTime(t.ReconciledAt), formatFlowOptTime(t.UnblockedAt), strconv.FormatBool(t.Blocked))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func writeFlowRequestFingerprint(writeLine func(parts ...string), ds flowProjectDataset, r loadedRequest) {
	writeLine("r", r.ID, r.State, r.CreatedAt.Format(time.RFC3339Nano), formatFlowOptTime(r.StartedAt), formatFlowOptTime(r.CompletedAt), formatFlowOptTime(r.ExternalClosedAt), formatFlowOptTime(r.RejectedAt))
	for _, card := range ds.metrics.cardsByReq[r.ID] {
		writeLine("card", card.ID, card.State, card.ReviewStatus, strconv.FormatInt(card.Version, 10), formatFlowOptTime(card.CreatedAt))
		for _, tr := range ds.metrics.transitions[card.ID] {
			writeLine("tr", strconv.FormatInt(tr.RowID, 10), tr.From, tr.To, tr.Action, tr.CreatedAt.Format(time.RFC3339Nano))
		}
	}
	for _, chk := range ds.checksByReq[r.ID] {
		writeLine("c", chk.ID, string(chk.Kind), strconv.Itoa(chk.Attempt), chk.StartedAt, formatFlowOptTime(chk.FinishedAtTime), string(chk.Outcome))
	}
	for _, rv := range ds.metrics.reviews[r.ID] {
		writeLine("rv", rv.ID, rv.CardID, strconv.FormatInt(rv.ResultVersion, 10), string(rv.State), rv.CreatedAt.Format(time.RFC3339Nano), formatFlowOptTime(rv.StartedAt), formatFlowOptTime(rv.FinishedAt), string(rv.TelemetryStatus))
	}
	for _, d := range ds.metrics.decisions[r.ID] {
		writeLine("d", d.ID, d.CreatedAt.Format(time.RFC3339Nano), formatFlowOptTime(d.AnsweredAt), string(d.ResponderKind))
	}
	for _, ev := range ds.planEvents[r.ID] {
		writeLine("plan_ev", ev.Kind, ev.At.Format(time.RFC3339Nano), strconv.FormatBool(ev.Active))
	}
	for _, p := range ds.reviewPauses[r.ID] {
		writeLine("rp", p.PauseID, p.CardID, p.ReviewID, p.Mode, p.PausedAt.Format(time.RFC3339Nano), p.UpdatedAt.Format(time.RFC3339Nano))
	}
	for _, st := range ds.repeatStops[r.ID] {
		writeLine("rs", st.StopID, st.CardID, st.ReviewID, strconv.FormatInt(st.ResultVersion, 10), st.HeadRevision, st.State, st.CreatedAt.Format(time.RFC3339Nano), formatFlowOptTime(st.ClearedAt))
	}
	for _, ev := range ds.candidateReadyEvents[r.ID] {
		writeLine("rcr", strconv.FormatInt(ev.Seq, 10), ev.EventID, ev.CardID, strconv.FormatInt(ev.ResultVersion, 10), ev.ReviewID, ev.Revision, ev.OccurredAt.Format(time.RFC3339Nano))
	}
	for _, m := range ds.metrics.messages[r.ID] {
		writeLine("m", m.ID, m.Author, m.Recipient, m.CreatedAt.Format(time.RFC3339Nano), strconv.FormatBool(m.ReleasedBlock), string(m.ResponderKind))
	}
	for _, ev := range ds.metrics.blockEvents[r.ID] {
		writeLine("be", ev.EventID, ev.Participant, ev.OccurredAt.Format(time.RFC3339Nano))
		if ev.ResolvedAt != nil {
			writeLine("ber", ev.EventID, formatFlowOptTime(ev.ResolvedAt))
		}
	}
	if ec, ok := ds.metrics.externalCompletions[r.ID]; ok {
		writeLine("ec", ec.RequestID, ec.Revision, string(ec.AssistanceSource), ec.RecordedAt.Format(time.RFC3339Nano))
	}
	for _, ar := range ds.metrics.acceptanceRuns[r.ID] {
		writeLine("ar", ar.ID, ar.CardID, strconv.FormatInt(ar.ResultVersion, 10), strconv.Itoa(ar.Attempt), string(ar.State), ar.RequestedBy, ar.SupersededBy, ar.CreatedAt.Format(time.RFC3339Nano), formatFlowOptTime(ar.StartedAt), formatFlowOptTime(ar.FinishedAt))
	}
	for _, aw := range ds.metrics.acceptanceWaivers[r.ID] {
		writeLine("aw", aw.ID, aw.CheckID, aw.Revision, aw.CreatedAt.Format(time.RFC3339Nano))
	}
}

func formatFlowOptTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func formatOptTimePtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339Nano)
	return &s
}

type projectedUnit struct {
	unit              loadedFlowUnit
	item              FlowUnitListItem
	attempts          []FlowAttemptHistory
	waitBundle        waitIntervalBundle
	deliveredInWindow bool
	leadPoint         *FlowLeadTimePoint
}

func buildProjectFlowReport(ds flowProjectDataset, q ProjectFlowMetricsQuery, bucket string, w resolvedWindow, snapshotID string) (ProjectFlowMetricsReport, error) {
	timelines := buildTimelines(ds.metrics, w.endAt)

	projected := make([]projectedUnit, 0, len(ds.units))
	projByID := make(map[string]projectedUnit, len(ds.units))
	for _, u := range ds.units {
		if !w.beforeEnd(u.ArrivedAt) {
			continue
		}
		pu := projectFlowUnit(ds, u, timelines, w)
		projected = append(projected, pu)
		projByID[u.ID] = pu
	}

	unlinked := collectUnlinkedRequests(ds, w)
	summary := buildFlowSummary(ds, projected, unlinked, w)
	series := buildFlowSeries(ds, projected, bucket, w)

	report := ProjectFlowMetricsReport{
		ProjectID:  q.ProjectID,
		Archived:   ds.project.Archived,
		SnapshotID: snapshotID,
		Window: FlowMetricsWindow{
			AsOf:     w.asOf.Format(time.RFC3339Nano),
			From:     w.from.Format(time.RFC3339Nano),
			To:       w.endAt.Format(time.RFC3339Nano),
			Timezone: ds.timezone,
			Bucket:   bucket,
		},
		Summary: summary,
		Series:  series,
	}

	if q.List != "" {
		limit := q.Limit
		if limit == 0 {
			limit = DefaultFlowPageLimit
		}
		page, err := buildFlowListPage(q.ProjectID, snapshotID, q.List, projected, unlinked, q.After, limit)
		if err != nil {
			return ProjectFlowMetricsReport{}, err
		}
		report.List = &page
	}

	if q.UnitID != "" {
		pu, ok := projByID[q.UnitID]
		if !ok {
			return ProjectFlowMetricsReport{}, &domain.Error{Code: "not_found", Message: "flow unit not found"}
		}
		var delivRev, targetRev string
		if pu.item.State == FlowUnitStateDelivered {
			delivRev = pu.unit.DeliveredRevision
			targetRev = pu.unit.DeliveredTargetRevision
		}
		report.Unit = &FlowUnitHistory{
			Item:         pu.item,
			DeliveredRev: delivRev,
			TargetRev:    targetRev,
			Attempts:     pu.attempts,
		}
	}

	return report, nil
}

func cutoffBefore(ts, cutoff time.Time, strict bool) bool {
	if strict {
		return ts.Before(cutoff)
	}
	return !ts.After(cutoff)
}

func unitStateAt(ds flowProjectDataset, u loadedFlowUnit, cutoff time.Time, strict bool, asOf time.Time) (state string, committed *time.Time, delivered *time.Time, cancelled *time.Time, awaitingSince *time.Time, latestAttempt *loadedFlowAttempt) {
	if u.CommittedAt != nil && cutoffBefore(*u.CommittedAt, cutoff, strict) {
		c := *u.CommittedAt
		committed = &c
	}
	if u.Outcome == domain.FlowOutcomeCancelled && u.CancelledAt != nil && cutoffBefore(*u.CancelledAt, cutoff, strict) {
		c := *u.CancelledAt
		cancelled = &c
	}
	if u.Outcome == domain.FlowOutcomeDelivered && u.DeliveredAt != nil && u.DeliveredRecordedAt != nil && !u.DeliveredRecordedAt.After(asOf) && cutoffBefore(*u.DeliveredAt, cutoff, strict) {
		d := *u.DeliveredAt
		delivered = &d
	}
	for i := range ds.attempts[u.ID] {
		if cutoffBefore(ds.attempts[u.ID][i].LinkedAt, cutoff, strict) {
			a := ds.attempts[u.ID][i]
			latestAttempt = &a
		}
	}
	if cancelled != nil {
		return FlowUnitStateCancelled, committed, nil, cancelled, nil, latestAttempt
	}
	if delivered != nil {
		return FlowUnitStateDelivered, committed, delivered, nil, nil, latestAttempt
	}
	if committed == nil {
		return FlowUnitStateIncoming, nil, nil, nil, nil, latestAttempt
	}
	if awaiting := latestAttemptClosedAt(ds, latestAttempt, cutoff, strict); awaiting != nil {
		return FlowUnitStateAwaitingDelivery, committed, nil, nil, awaiting, latestAttempt
	}
	return FlowUnitStateInProgress, committed, nil, nil, nil, latestAttempt
}

func latestAttemptClosedAt(ds flowProjectDataset, latest *loadedFlowAttempt, cutoff time.Time, strict bool) *time.Time {
	if latest == nil {
		return nil
	}
	req, ok := ds.metrics.requestByID[latest.RequestID]
	if !ok {
		return nil
	}
	if req.CompletedAt != nil && cutoffBefore(*req.CompletedAt, cutoff, strict) {
		t := *req.CompletedAt
		return &t
	}
	if req.ExternalClosedAt != nil && cutoffBefore(*req.ExternalClosedAt, cutoff, strict) {
		t := *req.ExternalClosedAt
		return &t
	}
	return nil
}

func projectFlowUnit(ds flowProjectDataset, u loadedFlowUnit, timelines map[string]cardTimeline, w resolvedWindow) projectedUnit {
	state, committed, delivered, cancelled, awaitingSince, latestAttempt := unitStateAt(ds, u, w.endAt, w.strictEnd, w.asOf)

	allAttempts := ds.attempts[u.ID]
	visibleAttempts := make([]loadedFlowAttempt, 0, len(allAttempts))
	for _, a := range allAttempts {
		if w.beforeEnd(a.LinkedAt) {
			visibleAttempts = append(visibleAttempts, a)
		}
	}

	var unitBundle waitIntervalBundle
	attemptHistories := make([]FlowAttemptHistory, 0, len(visibleAttempts))
	externalAssisted := false
	lateExternalDeclared := false
	var lastActivity *time.Time
	updateLast := func(ts time.Time) {
		if !w.beforeEnd(ts) {
			return
		}
		if lastActivity == nil || ts.After(*lastActivity) {
			t := ts
			lastActivity = &t
		}
	}
	updateLast(u.ArrivedAt)
	if committed != nil {
		updateLast(*committed)
	}

	for i, a := range visibleAttempts {
		var nextLinked *time.Time
		if i+1 < len(visibleAttempts) {
			t := visibleAttempts[i+1].LinkedAt
			nextLinked = &t
		}
		obsEnd := computeAttemptObsEnd(nextLinked, delivered, cancelled, w.endAt)
		ah, ab, ec, act := projectAttempt(ds, a, obsEnd, delivered != nil, timelines, w)
		attemptHistories = append(attemptHistories, ah)
		unitBundle.append(ab)
		if ec != nil {
			externalAssisted = true
			if delivered != nil && ec.RecordedAt.After(*delivered) {
				lateExternalDeclared = true
			}
		}
		if act != nil {
			updateLast(*act)
		}
	}

	if delivered != nil {
		updateLast(*delivered)
	}
	if cancelled != nil {
		updateLast(*cancelled)
	}

	item := buildFlowUnitListItem(ds, u, state, committed, delivered, cancelled, awaitingSince, latestAttempt, len(visibleAttempts), timelines, unitBundle, externalAssisted, lateExternalDeclared, lastActivity, w)
	pu := projectedUnit{
		unit:       u,
		item:       item,
		attempts:   attemptHistories,
		waitBundle: unitBundle,
	}
	if state == FlowUnitStateDelivered && delivered != nil && w.containsTime(*delivered) && committed != nil {
		pu.deliveredInWindow = true
		leadMS := max(int64(0), delivered.Sub(*committed).Milliseconds())
		waitStartMS := max(int64(0), committed.Sub(u.ArrivedAt).Milliseconds())
		pu.leadPoint = &FlowLeadTimePoint{
			UnitID:         u.ID,
			Boundary:       u.Boundary,
			DeliverySource: u.DeliverySource,
			DeliveredAt:    delivered.Format(time.RFC3339Nano),
			LeadTimeMS:     leadMS,
			WaitToStartMS:  waitStartMS,
			ExternalAssist: externalAssisted,
			LateRecorded:   item.LateRecorded,
			AttemptsCount:  len(visibleAttempts),
			CurrentReqID:   item.CurrentRequestID,
		}
	}
	return pu
}

func computeAttemptObsEnd(nextLinked, delivered, cancelled *time.Time, windowEnd time.Time) time.Time {
	end := windowEnd
	if nextLinked != nil && nextLinked.Before(end) {
		end = *nextLinked
	}
	if delivered != nil && delivered.Before(end) {
		end = *delivered
	}
	if cancelled != nil && cancelled.Before(end) {
		end = *cancelled
	}
	return end
}

func projectAttempt(ds flowProjectDataset, a loadedFlowAttempt, obsEnd time.Time, unitDeliveredAtCutoff bool, timelines map[string]cardTimeline, w resolvedWindow) (FlowAttemptHistory, waitIntervalBundle, *loadedExternalCompletion, *time.Time) {
	req := ds.metrics.requestByID[a.RequestID]
	obsStart := req.CreatedAt
	if a.LinkedAt.Before(obsStart) {
		obsStart = a.LinkedAt
	}
	reqStateAtEnd := requestStateAtCutoff(req, w)

	var lastAct *time.Time
	mark := func(t time.Time) {
		if !w.beforeEnd(t) {
			return
		}
		if lastAct == nil || t.After(*lastAct) {
			v := t
			lastAct = &v
		}
	}
	mark(req.CreatedAt)
	if req.StartedAt != nil {
		mark(*req.StartedAt)
	}
	if req.CompletedAt != nil {
		mark(*req.CompletedAt)
	}
	if req.ExternalClosedAt != nil {
		mark(*req.ExternalClosedAt)
	}
	if req.RejectedAt != nil {
		mark(*req.RejectedAt)
	}

	bundle, unblockCount := computeAttemptWaits(ds, req, obsStart, obsEnd, w, mark)
	stageTime, reworkReturns := computeAttemptCardsSummary(ds, req.ID, timelines, w, mark)
	checks := visibleChecksForAttempt(ds.checksByReq[req.ID], obsEnd, w, mark)
	turns := turnsForRequest(ds.metrics.turns, req.ID)
	usage := buildUsage(turns, w)
	revTel := buildReviewTelemetryCoverage(ds.metrics.reviews[req.ID], w, false)

	var ecPtr *loadedExternalCompletion
	var domEC *domain.ExternalCompletion
	if ec, ok := ds.metrics.externalCompletions[req.ID]; ok && externalCompletionVisibleAt(ec, unitDeliveredAtCutoff, w) {
		c := ec
		ecPtr = &c
		domEC = &domain.ExternalCompletion{
			RequestID: ec.RequestID,
			Claimed:   domain.ExternalCompletionClaimed{Revision: ec.Revision, AssistanceSource: ec.AssistanceSource},
			Observed:  domain.ExternalCompletionObserved{RecordedAt: ec.RecordedAt.Format(time.RFC3339Nano), RecordedByCredential: domain.RequestOwner},
		}
	}

	var completedAt, extClosedAt *string
	if req.CompletedAt != nil && w.beforeEnd(*req.CompletedAt) {
		completedAt = formatOptTimePtr(req.CompletedAt)
	}
	if req.ExternalClosedAt != nil && w.beforeEnd(*req.ExternalClosedAt) {
		extClosedAt = formatOptTimePtr(req.ExternalClosedAt)
	}
	var startedAt *string
	if req.StartedAt != nil && w.beforeEnd(*req.StartedAt) {
		startedAt = formatOptTimePtr(req.StartedAt)
	}

	ah := FlowAttemptHistory{
		AttemptSeq:         a.AttemptSeq,
		RequestID:          a.RequestID,
		PreviousRequestID:  a.PreviousRequestID,
		LinkedAt:           a.LinkedAt.Format(time.RFC3339Nano),
		State:              reqStateAtEnd,
		CreatedAt:          req.CreatedAt.Format(time.RFC3339Nano),
		StartedAt:          startedAt,
		CompletedAt:        completedAt,
		ExternalClosedAt:   extClosedAt,
		ObservationEnd:     obsEnd.Format(time.RFC3339Nano),
		ReworkReturns:      reworkReturns,
		UnblockCount:       unblockCount,
		ReviewRounds:       countVisibleReviews(ds.metrics.reviews[req.ID], w),
		ExternalChecks:     checks,
		ExternalCompletion: domEC,
		CardStageTime:      stageTime,
		Waits:              bundle.breakdown(),
		Usage:              usage,
		ReviewTelemetry:    revTel,
	}
	return ah, bundle, ecPtr, lastAct
}

func requestStateAtCutoff(req loadedRequest, w resolvedWindow) string {
	if req.CompletedAt != nil && w.beforeEnd(*req.CompletedAt) {
		return "done"
	}
	if req.ExternalClosedAt != nil && w.beforeEnd(*req.ExternalClosedAt) {
		return domain.RequestClosedExternal
	}
	if req.RejectedAt != nil && w.beforeEnd(*req.RejectedAt) {
		return domain.RequestPlanRejected
	}
	if req.StartedAt != nil && w.beforeEnd(*req.StartedAt) {
		return "in_progress"
	}
	return "todo"
}

func computeAttemptWaits(ds flowProjectDataset, req loadedRequest, obsStart, obsEnd time.Time, w resolvedWindow, mark func(time.Time)) (waitIntervalBundle, int) {
	var b waitIntervalBundle
	execEnd := obsEnd
	if req.CompletedAt != nil && req.CompletedAt.Before(execEnd) {
		execEnd = *req.CompletedAt
	}
	if req.ExternalClosedAt != nil && req.ExternalClosedAt.Before(execEnd) {
		execEnd = *req.ExternalClosedAt
	}
	if req.RejectedAt != nil && req.RejectedAt.Before(execEnd) {
		execEnd = *req.RejectedAt
	}
	collectAttemptDecisionWaits(ds.metrics.decisions[req.ID], obsStart, obsEnd, execEnd, w, &b, mark)
	unblockCount := collectAttemptBlockWaits(ds, req, obsStart, obsEnd, execEnd, w, &b, mark)
	collectAttemptReviewWaits(ds.metrics.reviews[req.ID], obsStart, obsEnd, w, &b, mark)
	collectAttemptAcceptanceRunWaits(ds.metrics.acceptanceRuns[req.ID], obsStart, obsEnd, w, &b, mark)
	collectAttemptExternalCheckWaits(ds.checksByReq[req.ID], obsStart, obsEnd, w, &b, mark)
	if closedAt := attemptClosedAt(req, w); closedAt != nil && obsEnd.After(*closedAt) {
		if iv, ok := clipToObsAndWindow(*closedAt, obsEnd, obsStart, obsEnd, w); ok {
			b.deliveryWait = append(b.deliveryWait, iv)
		}
	}
	collectAttemptActiveACP(ds.metrics.turns, req.ID, obsStart, obsEnd, w, &b, mark)
	return b, unblockCount
}

func collectAttemptDecisionWaits(decs []loadedDecision, obsStart, obsEnd, execEnd time.Time, w resolvedWindow, b *waitIntervalBundle, mark func(time.Time)) {
	for _, d := range decs {
		if !w.beforeEnd(d.CreatedAt) || !d.CreatedAt.Before(execEnd) {
			continue
		}
		mark(d.CreatedAt)
		end := execEnd
		answeredAtCutoff := false
		if d.Answered && d.AnsweredAt != nil && w.beforeEnd(*d.AnsweredAt) {
			mark(*d.AnsweredAt)
			if d.AnsweredAt.Before(end) {
				end = *d.AnsweredAt
			}
			answeredAtCutoff = true
		}
		if iv, ok := clipToObsAndWindow(d.CreatedAt, end, obsStart, obsEnd, w); ok {
			b.decisions = append(b.decisions, iv)
			addResponderWait(b, iv, answeredAtCutoff, d.ResponderKind)
		}
	}
}

func collectAttemptReviewWaits(revs []loadedReview, obsStart, obsEnd time.Time, w resolvedWindow, b *waitIntervalBundle, mark func(time.Time)) {
	for _, rv := range revs {
		if !w.beforeEnd(rv.CreatedAt) || !rv.CreatedAt.Before(obsEnd) {
			continue
		}
		mark(rv.CreatedAt)
		rvEnd := obsEnd
		if rv.FinishedAt != nil && w.beforeEnd(*rv.FinishedAt) {
			mark(*rv.FinishedAt)
			if rv.FinishedAt.Before(rvEnd) {
				rvEnd = *rv.FinishedAt
			}
		}
		if rv.StartedAt != nil && w.beforeEnd(*rv.StartedAt) && rv.StartedAt.Before(rvEnd) {
			mark(*rv.StartedAt)
			if qiv, ok := clipToObsAndWindow(rv.CreatedAt, *rv.StartedAt, obsStart, obsEnd, w); ok {
				b.reviewQueue = append(b.reviewQueue, qiv)
			}
			if riv, ok := clipToObsAndWindow(*rv.StartedAt, rvEnd, obsStart, obsEnd, w); ok {
				b.reviewRun = append(b.reviewRun, riv)
			}
		} else if qiv, ok := clipToObsAndWindow(rv.CreatedAt, rvEnd, obsStart, obsEnd, w); ok {
			b.reviewQueue = append(b.reviewQueue, qiv)
		}
	}
}

func collectAttemptExternalCheckWaits(checks []loadedFlowCheck, obsStart, obsEnd time.Time, w resolvedWindow, b *waitIntervalBundle, mark func(time.Time)) {
	for _, chk := range checks {
		if !w.beforeEnd(chk.StartedAtTime) || !chk.StartedAtTime.Before(obsEnd) {
			continue
		}
		mark(chk.StartedAtTime)
		chkEnd := obsEnd
		if chk.FinishedAtTime != nil && w.beforeEnd(*chk.FinishedAtTime) {
			mark(*chk.FinishedAtTime)
			if chk.FinishedAtTime.Before(chkEnd) {
				chkEnd = *chk.FinishedAtTime
			}
		}
		if iv, ok := clipToObsAndWindow(chk.StartedAtTime, chkEnd, obsStart, obsEnd, w); ok {
			b.extChecks = append(b.extChecks, iv)
		}
	}
}

func externalCompletionVisibleAt(ec loadedExternalCompletion, unitDeliveredAtCutoff bool, w resolvedWindow) bool {
	if w.beforeEnd(ec.RecordedAt) {
		return true
	}
	return unitDeliveredAtCutoff && !ec.RecordedAt.After(w.asOf)
}

func collectAttemptActiveACP(turns []loadedTurn, reqID string, obsStart, obsEnd time.Time, w resolvedWindow, b *waitIntervalBundle, mark func(time.Time)) {
	for _, t := range turns {
		if t.RequestID != reqID || !w.beforeEnd(t.ClaimedAt) || !t.ClaimedAt.Before(obsEnd) {
			continue
		}
		mark(t.ClaimedAt)
		if t.EndedAt == nil && t.ReconciledAt != nil {
			if w.beforeEnd(*t.ReconciledAt) {
				mark(*t.ReconciledAt)
			}
			if _, ok := clipToObsAndWindow(t.ClaimedAt, *t.ReconciledAt, obsStart, obsEnd, w); ok {
				b.unknownCount++
			}
			continue
		}
		tEnd := obsEnd
		if t.EndedAt != nil && w.beforeEnd(*t.EndedAt) {
			mark(*t.EndedAt)
			if t.EndedAt.Before(tEnd) {
				tEnd = *t.EndedAt
			}
		}
		if iv, ok := clipToObsAndWindow(t.ClaimedAt, tEnd, obsStart, obsEnd, w); ok {
			b.activeACP = append(b.activeACP, iv)
		}
	}
}

func attemptClosedAt(req loadedRequest, w resolvedWindow) *time.Time {
	if req.CompletedAt != nil && w.beforeEnd(*req.CompletedAt) {
		return req.CompletedAt
	}
	if req.ExternalClosedAt != nil && w.beforeEnd(*req.ExternalClosedAt) {
		return req.ExternalClosedAt
	}
	return nil
}

func collectAttemptBlockWaits(ds flowProjectDataset, req loadedRequest, obsStart, obsEnd, execEnd time.Time, w resolvedWindow, b *waitIntervalBundle, mark func(time.Time)) int {
	releaseMsgs := collectReleaseMessages(ds.metrics.messages[req.ID], obsEnd, w, mark)
	collectTurnBlockWaits(ds.metrics.turns, req.ID, releaseMsgs, obsStart, obsEnd, execEnd, w, b)
	collectEventBlockWaits(ds.metrics.blockEvents[req.ID], releaseMsgs, obsStart, obsEnd, execEnd, w, b, mark)
	return len(releaseMsgs)
}

func collectReleaseMessages(msgs []loadedMessage, obsEnd time.Time, w resolvedWindow, mark func(time.Time)) []loadedMessage {
	var releaseMsgs []loadedMessage
	for _, m := range msgs {
		if !w.beforeEnd(m.CreatedAt) || m.CreatedAt.After(obsEnd) {
			continue
		}
		mark(m.CreatedAt)
		if m.Author == domain.RequestOwner && m.ReleasedBlock {
			releaseMsgs = append(releaseMsgs, m)
		}
	}
	return releaseMsgs
}

func findReleaseMessage(releaseMsgs []loadedMessage, participant string, since time.Time) *loadedMessage {
	for i := range releaseMsgs {
		if releaseMsgs[i].Recipient == participant && !releaseMsgs[i].CreatedAt.Before(since) {
			return &releaseMsgs[i]
		}
	}
	return nil
}

func collectTurnBlockWaits(turns []loadedTurn, reqID string, releaseMsgs []loadedMessage, obsStart, obsEnd, execEnd time.Time, w resolvedWindow, b *waitIntervalBundle) {
	for _, t := range turns {
		if t.RequestID != reqID || !t.Blocked {
			continue
		}
		start := t.EndedAt
		if start == nil {
			start = t.ReconciledAt
		}
		if start == nil {
			b.unknownCount++
			continue
		}
		if !w.beforeEnd(*start) || !start.Before(execEnd) {
			continue
		}
		end := execEnd
		relMsg := findReleaseMessage(releaseMsgs, t.Participant, *start)
		var respKind domain.ExternalAssistanceSource
		hasResp := false
		if relMsg != nil && relMsg.CreatedAt.Before(end) {
			end = relMsg.CreatedAt
			respKind = relMsg.ResponderKind
			hasResp = true
		}
		if t.UnblockedAt != nil && w.beforeEnd(*t.UnblockedAt) && t.UnblockedAt.Before(end) {
			end = *t.UnblockedAt
		}
		if iv, ok := clipToObsAndWindow(*start, end, obsStart, obsEnd, w); ok {
			b.blocks = append(b.blocks, iv)
			addResponderWait(b, iv, hasResp, respKind)
		}
	}
}

func collectEventBlockWaits(events []loadedBlockEvent, releaseMsgs []loadedMessage, obsStart, obsEnd, execEnd time.Time, w resolvedWindow, b *waitIntervalBundle, mark func(time.Time)) {
	for _, ev := range events {
		if ev.Participant == "" || !w.beforeEnd(ev.OccurredAt) || !ev.OccurredAt.Before(execEnd) {
			continue
		}
		mark(ev.OccurredAt)
		end := execEnd
		relMsg := findReleaseMessage(releaseMsgs, ev.Participant, ev.OccurredAt)
		var respKind domain.ExternalAssistanceSource
		hasResp := false
		if relMsg != nil && relMsg.CreatedAt.Before(end) {
			end = relMsg.CreatedAt
			respKind = relMsg.ResponderKind
			hasResp = true
		}
		if ev.ResolvedAt != nil && w.beforeEnd(*ev.ResolvedAt) && ev.ResolvedAt.Before(end) {
			end = *ev.ResolvedAt
			respKind = ""
			hasResp = false
		}
		if iv, ok := clipToObsAndWindow(ev.OccurredAt, end, obsStart, obsEnd, w); ok {
			b.blocks = append(b.blocks, iv)
			addResponderWait(b, iv, hasResp, respKind)
		}
	}
}

func addResponderWait(b *waitIntervalBundle, iv timeInterval, resolved bool, kind domain.ExternalAssistanceSource) {
	if !resolved {
		b.unknownResp = append(b.unknownResp, iv)
		return
	}
	switch kind {
	case domain.ExternalAssistanceHuman:
		b.human = append(b.human, iv)
	case domain.ExternalAssistanceInitiatorAgent:
		b.initiator = append(b.initiator, iv)
	default:
		b.unknownResp = append(b.unknownResp, iv)
	}
}

func clipToObsAndWindow(start, end, obsStart, obsEnd time.Time, w resolvedWindow) (timeInterval, bool) {
	if start.Before(obsStart) {
		start = obsStart
	}
	if end.After(obsEnd) {
		end = obsEnd
	}
	if !end.After(start) {
		return timeInterval{}, false
	}
	return clipInterval(timeInterval{start: start, end: end}, w)
}

func computeAttemptCardsSummary(ds flowProjectDataset, reqID string, timelines map[string]cardTimeline, w resolvedWindow, mark func(time.Time)) (map[string]StageTimeMetric, int) {
	stageTotals := make(map[string]int64, len(activeCardStages))
	stageKnown := make(map[string]int, len(activeCardStages))
	stageUnknown := make(map[string]int, len(activeCardStages))
	reworkReturns := 0

	for _, c := range ds.metrics.cardsByReq[reqID] {
		tl := timelines[c.ID]
		cf := buildCardFlow(c, timelines, w)
		for st, m := range cf.StageTime {
			if m.TotalMS != nil {
				stageTotals[st] += *m.TotalMS
			}
			stageKnown[st] += m.KnownCards
			stageUnknown[st] += m.UnknownCards
		}
		cq := buildCardQuality(tl, w)
		reworkReturns += cq.ReworkReturns
		for _, tr := range ds.metrics.transitions[c.ID] {
			mark(tr.CreatedAt)
		}
	}

	out := make(map[string]StageTimeMetric, len(activeCardStages))
	for _, st := range activeCardStages {
		m := StageTimeMetric{KnownCards: stageKnown[st], UnknownCards: stageUnknown[st]}
		if m.KnownCards > 0 {
			v := stageTotals[st]
			m.TotalMS = &v
		}
		out[st] = m
	}
	return out, reworkReturns
}

func visibleChecksForAttempt(all []loadedFlowCheck, obsEnd time.Time, w resolvedWindow, mark func(time.Time)) []domain.FlowCheck {
	out := make([]domain.FlowCheck, 0, len(all))
	for _, chk := range all {
		if !w.beforeEnd(chk.StartedAtTime) || !chk.StartedAtTime.Before(obsEnd) && !chk.StartedAtTime.Equal(obsEnd) {
			continue
		}
		mark(chk.StartedAtTime)
		c := chk.FlowCheck
		if chk.FinishedAtTime != nil && !w.beforeEnd(*chk.FinishedAtTime) {
			c.FinishedAt = nil
			c.Outcome = domain.FlowCheckOutcomeOpen
		}
		out = append(out, c)
	}
	return out
}

func turnsForRequest(all []loadedTurn, reqID string) []loadedTurn {
	var out []loadedTurn
	for _, t := range all {
		if t.RequestID == reqID {
			out = append(out, t)
		}
	}
	return out
}

func countVisibleReviews(revs []loadedReview, w resolvedWindow) int {
	n := 0
	for _, rv := range revs {
		if w.beforeEnd(rv.CreatedAt) {
			n++
		}
	}
	return n
}

func buildReviewTelemetryCoverage(revs []loadedReview, w resolvedWindow, clipToFrom bool) FlowReviewTelemetryCoverage {
	var out FlowReviewTelemetryCoverage
	var durSum, tokSum int64
	hasDur, hasTok := false, false
	for _, rv := range revs {
		if clipToFrom {
			if !w.containsTime(rv.CreatedAt) {
				continue
			}
		} else if !w.beforeEnd(rv.CreatedAt) {
			continue
		}
		out.TotalRounds++
		if rv.FinishedAt == nil || !w.beforeEnd(*rv.FinishedAt) {
			out.UnknownRounds++
			continue
		}
		switch rv.TelemetryStatus {
		case domain.RequestReviewTelemetryComplete:
			out.CompleteRounds++
		case domain.RequestReviewTelemetryPartial:
			out.PartialRounds++
		case domain.RequestReviewTelemetryUnavailable:
			out.UnavailableRounds++
		default:
			out.UnknownRounds++
		}
		if rv.TelemetryDurationMS != nil {
			durSum += *rv.TelemetryDurationMS
			hasDur = true
		}
		if rv.TelemetryTokens != nil {
			tokSum += *rv.TelemetryTokens
			hasTok = true
		}
	}
	if hasDur {
		out.KnownDurationMS = &durSum
	}
	if hasTok {
		out.KnownTokens = &tokSum
	}
	return out
}

func buildFlowUnitListItem(
	ds flowProjectDataset,
	u loadedFlowUnit,
	state string,
	committed, delivered, cancelled, awaitingSince *time.Time,
	latestAttempt *loadedFlowAttempt,
	attemptsCount int,
	timelines map[string]cardTimeline,
	bundle waitIntervalBundle,
	externalAssisted, lateExternalDeclared bool,
	lastActivity *time.Time,
	w resolvedWindow,
) FlowUnitListItem {
	curReqID := u.CurrentRequestID
	curReqState := ""
	if latestAttempt != nil {
		curReqID = latestAttempt.RequestID
		if req, ok := ds.metrics.requestByID[curReqID]; ok {
			curReqState = requestStateAtCutoff(req, w)
		}
	}

	var ageMS, waitStartMS, leadMS *int64
	if committed != nil {
		ws := max(int64(0), committed.Sub(u.ArrivedAt).Milliseconds())
		waitStartMS = &ws
		if state == FlowUnitStateInProgress || state == FlowUnitStateAwaitingDelivery {
			age := max(int64(0), w.endAt.Sub(*committed).Milliseconds())
			ageMS = &age
		}
		if state == FlowUnitStateDelivered && delivered != nil {
			lt := max(int64(0), delivered.Sub(*committed).Milliseconds())
			leadMS = &lt
		}
	}

	lateRecorded := false
	var delivRecAt *string
	var delivSource domain.FlowDeliverySource
	if state == FlowUnitStateDelivered && delivered != nil {
		delivSource = u.DeliverySource
		delivRecAt = formatOptTimePtr(u.DeliveredRecordedAt)
		if u.DeliveredRecordedAt != nil && u.DeliveredRecordedAt.After(*delivered) {
			lateRecorded = true
		}
	}

	cardStages := activeCardStagesForRequest(ds, curReqID, timelines, w)
	waitReasons, reqAction, reviewCandidates := liveWaitReasonsForUnit(ds, state, curReqID, w)

	return FlowUnitListItem{
		UnitID:                  u.ID,
		State:                   state,
		Boundary:                u.Boundary,
		TargetBranch:            u.TargetBranch,
		ArrivedAt:               u.ArrivedAt.Format(time.RFC3339Nano),
		CommittedAt:             formatOptTimePtr(committed),
		AgeMS:                   ageMS,
		WaitToStartMS:           waitStartMS,
		LeadTimeMS:              leadMS,
		DeliveredAt:             formatOptTimePtr(delivered),
		DeliveredRecordedAt:     delivRecAt,
		DeliverySource:          delivSource,
		LateRecorded:            lateRecorded,
		CancelledAt:             formatOptTimePtr(cancelled),
		AwaitingSince:           formatOptTimePtr(awaitingSince),
		CurrentRequestID:        curReqID,
		CurrentRequestState:     curReqState,
		AccountingCancelledOpen: state == FlowUnitStateCancelled && curReqState != "" && !domain.IsRequestClosed(curReqState),
		AttemptsCount:           attemptsCount,
		ActiveCardStages:        cardStages,
		WaitReasons:             waitReasons,
		RequiredAction:          reqAction,
		ReviewCandidates:        reviewCandidates,
		LastActivityAt:          formatOptTimePtr(lastActivity),
		ExternalAssisted:        externalAssisted,
		LateExternalDeclared:    lateExternalDeclared,
		Waits:                   bundle.breakdown(),
	}
}

func activeCardStagesForRequest(ds flowProjectDataset, reqID string, timelines map[string]cardTimeline, w resolvedWindow) []string {
	req, ok := ds.metrics.requestByID[reqID]
	if !ok || attemptClosedAt(req, w) != nil {
		return []string{}
	}
	seen := make(map[string]bool)
	for _, c := range ds.metrics.cardsByReq[reqID] {
		tl := timelines[c.ID]
		st, exists, known := tl.stageAtBacklog(w)
		if known && exists && st != "" && st != "done" {
			seen[st] = true
		}
	}
	stages := make([]string, 0, len(seen))
	for _, st := range activeCardStages {
		if seen[st] {
			stages = append(stages, st)
		}
	}
	return stages
}

func planApprovalStatusAtCutoff(ds flowProjectDataset, reqID string, w resolvedWindow) string {
	req, ok := ds.metrics.requestByID[reqID]
	if !ok || !req.PlanApprovalRequired || !w.beforeEnd(req.CreatedAt) {
		return ""
	}
	status := domain.PlanApprovalPendingProposal
	for _, ev := range ds.planEvents[reqID] {
		if !w.beforeEnd(ev.At) {
			break
		}
		switch ev.Kind {
		case "plan_research_queued":
			status = domain.PlanApprovalPendingProposal
		case domain.RequestEventPlanProposalReady:
			status = domain.PlanApprovalAwaitingApproval
		case domain.RequestEventPlanResearchBlocked:
			status = domain.PlanApprovalResearchBlocked
		case domain.RequestEventPlanApproved:
			status = domain.PlanApprovalApproved
		case domain.RequestEventPlanRevisionRequested:
			status = domain.PlanApprovalPendingProposal
		case domain.RequestEventPlanRejected:
			status = domain.PlanApprovalRejected
		}
	}
	return status
}

func planApprovalWaitReasonAndAction(planStatus string) (string, string) {
	switch planStatus {
	case domain.PlanApprovalAwaitingApproval:
		return "plan_approval", "decide_plan"
	case domain.PlanApprovalResearchBlocked:
		return "plan_research_blocked", "retry_or_reject_plan"
	case domain.PlanApprovalPendingProposal:
		return "plan_research_pending", ""
	default:
		return "", ""
	}
}

func appendLiveReviewWaitReasons(reasons []string, action string, revState liveReviewWaitState) ([]string, string) {
	if revState.hasRepeatStop {
		reasons = append(reasons, "review_repeat_stop")
		if action == "" || action == "unblock_or_recover" {
			action = "review_repeat_clear"
		}
	}
	if revState.hasPaused {
		reasons = append(reasons, "review_paused")
		if action == "" {
			action = "review_continue_or_resume"
		}
	}
	if revState.hasLocalRework {
		reasons = append(reasons, "review_local_rework")
	}
	if revState.hasCandidateReady {
		reasons = append(reasons, "review_candidate_ready")
		if action == "" {
			action = "review_continue_or_close"
		}
	}
	if revState.hasLocalRework && action == "" {
		action = "review_rework_or_resume"
	}
	return reasons, action
}

func liveWaitReasonsForUnit(ds flowProjectDataset, state, reqID string, w resolvedWindow) ([]string, string, []FlowReviewCandidate) {
	if state == FlowUnitStateDelivered || state == FlowUnitStateCancelled {
		return []string{}, "", nil
	}
	reasons := make([]string, 0, 8)
	action := ""
	if state == FlowUnitStateAwaitingDelivery {
		reasons = append(reasons, "awaiting_delivery")
		action = "confirm_delivery"
	}
	if planStatus := planApprovalStatusAtCutoff(ds, reqID, w); planStatus != "" && planStatus != domain.PlanApprovalApproved {
		if r, act := planApprovalWaitReasonAndAction(planStatus); r != "" {
			reasons = append(reasons, r)
			if action == "" {
				action = act
			}
		}
		return reasons, action, nil
	}
	if hasOpenDecisionAt(ds, reqID, w) {
		reasons = append(reasons, "owner_decision")
		if action == "" {
			action = "answer_decision"
		}
	}
	if hasOpenBlockAt(ds, reqID, w) {
		reasons = append(reasons, "blocked")
		if action == "" {
			action = "unblock_or_recover"
		}
	}
	revState := evaluateLiveReviewWaitsForUnit(ds, reqID, w)
	reasons, action = appendLiveReviewWaitReasons(reasons, action, revState)
	if hasOpenReviewOrCheckAt(ds, reqID, w) {
		reasons = append(reasons, "check_running")
	}
	if state == FlowUnitStateIncoming {
		reasons = append(reasons, "not_started")
		if action == "" {
			action = "start_request"
		}
	}
	return reasons, action, revState.candidates
}

func hasOpenDecisionAt(ds flowProjectDataset, reqID string, w resolvedWindow) bool {
	req, ok := ds.metrics.requestByID[reqID]
	if !ok || attemptClosedAt(req, w) != nil {
		return false
	}
	for _, d := range ds.metrics.decisions[reqID] {
		if !w.beforeEnd(d.CreatedAt) {
			continue
		}
		if !d.Answered || d.AnsweredAt == nil || !w.beforeEnd(*d.AnsweredAt) {
			return true
		}
	}
	return false
}

func hasReleaseMessageAfter(msgs []loadedMessage, part string, since time.Time, w resolvedWindow) bool {
	for _, m := range msgs {
		if m.Author == domain.RequestOwner && m.ReleasedBlock && m.Recipient == part && !m.CreatedAt.Before(since) && w.beforeEnd(m.CreatedAt) {
			return true
		}
	}
	return false
}

func hasOpenBlockAt(ds flowProjectDataset, reqID string, w resolvedWindow) bool {
	req, ok := ds.metrics.requestByID[reqID]
	if !ok || attemptClosedAt(req, w) != nil {
		return false
	}
	msgs := ds.metrics.messages[reqID]
	for _, ev := range ds.metrics.blockEvents[reqID] {
		if ev.Participant == "" || !w.beforeEnd(ev.OccurredAt) {
			continue
		}
		if hasReleaseMessageAfter(msgs, ev.Participant, ev.OccurredAt, w) {
			continue
		}
		if ev.ResolvedAt != nil && w.beforeEnd(*ev.ResolvedAt) {
			continue
		}
		return true
	}
	for _, t := range ds.metrics.turns {
		if t.RequestID != reqID || !t.Blocked {
			continue
		}
		start := t.EndedAt
		if start == nil {
			start = t.ReconciledAt
		}
		if start == nil || !w.beforeEnd(*start) {
			continue
		}
		if (t.UnblockedAt == nil || !w.beforeEnd(*t.UnblockedAt)) && !hasReleaseMessageAfter(msgs, t.Participant, *start, w) {
			return true
		}
	}
	return false
}

func hasOpenReviewOrCheckAt(ds flowProjectDataset, reqID string, w resolvedWindow) bool {
	for _, rv := range ds.metrics.reviews[reqID] {
		if w.beforeEnd(rv.CreatedAt) && (rv.FinishedAt == nil || !w.beforeEnd(*rv.FinishedAt)) {
			return true
		}
	}
	runs := ds.metrics.acceptanceRuns[reqID]
	if len(runs) > 0 {
		idx := indexAcceptanceRuns(runs)
		for _, ar := range runs {
			if !w.beforeEnd(ar.CreatedAt) || isAcceptanceRunSupersededInWindow(ar, idx, w) {
				continue
			}
			if ar.FinishedAt == nil || !w.beforeEnd(*ar.FinishedAt) {
				return true
			}
		}
	}
	for _, chk := range ds.checksByReq[reqID] {
		if w.beforeEnd(chk.StartedAtTime) && (chk.FinishedAtTime == nil || !w.beforeEnd(*chk.FinishedAtTime)) {
			return true
		}
	}
	return false
}

func compareRFC3339Instants(aRaw, bRaw string) int {
	ta, errA := parseRequiredRFC3339(aRaw)
	tb, errB := parseRequiredRFC3339(bRaw)
	if errA != nil || errB != nil {
		return strings.Compare(aRaw, bRaw)
	}
	if ta.Before(tb) {
		return -1
	}
	if ta.After(tb) {
		return 1
	}
	return 0
}

func addFlowWaitsBreakdown(dst *FlowWaitsBreakdown, src FlowWaitsBreakdown) {
	dst.DecisionWaitMS += src.DecisionWaitMS
	dst.BlockWaitMS += src.BlockWaitMS
	dst.ReviewQueueWaitMS += src.ReviewQueueWaitMS
	dst.ReviewRunWaitMS += src.ReviewRunWaitMS
	dst.AcceptanceChecksWaitMS += src.AcceptanceChecksWaitMS
	dst.ExternalChecksWaitMS += src.ExternalChecksWaitMS
	dst.CheckWaitMS += src.CheckWaitMS
	dst.DeliveryWaitMS += src.DeliveryWaitMS
	dst.ActiveACPMS += src.ActiveACPMS
	dst.DecisionAndCheckCombinedMS += src.DecisionAndCheckCombinedMS
	dst.DecisionAndCheckOverlapMS += src.DecisionAndCheckOverlapMS
	dst.AllWaitsCombinedMS += src.AllWaitsCombinedMS
	dst.AllWaitsOverlapMS += src.AllWaitsOverlapMS
	dst.ChecksDuringActiveACPMS += src.ChecksDuringActiveACPMS
	dst.ChecksOutsideActiveACPMS += src.ChecksOutsideActiveACPMS
	dst.HumanResponderWaitMS += src.HumanResponderWaitMS
	dst.InitiatorResponderWaitMS += src.InitiatorResponderWaitMS
	dst.UnknownResponderWaitMS += src.UnknownResponderWaitMS
	dst.UnknownIntervals += src.UnknownIntervals
}

func collectUnlinkedRequests(ds flowProjectDataset, w resolvedWindow) []FlowUnlinkedRequestItem {
	out := []FlowUnlinkedRequestItem{}
	for _, r := range ds.metrics.requests {
		if !w.beforeEnd(r.CreatedAt) {
			continue
		}
		if _, linked := ds.attemptByRQ[r.ID]; linked {
			continue
		}
		out = append(out, FlowUnlinkedRequestItem{
			RequestID: r.ID,
			State:     requestStateAtCutoff(r, w),
			CreatedAt: r.CreatedAt.Format(time.RFC3339Nano),
		})
	}
	slices.SortStableFunc(out, func(a, b FlowUnlinkedRequestItem) int {
		if cmp := compareRFC3339Instants(a.CreatedAt, b.CreatedAt); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.RequestID, b.RequestID)
	})
	return out
}

func buildFlowSummary(ds flowProjectDataset, projected []projectedUnit, unlinked []FlowUnlinkedRequestItem, w resolvedWindow) FlowSummary {
	var tp FlowBucketThroughput
	var stateCounts FlowCFDCounts
	var wipAgeAcc, waitStartAcc durationAccumulator
	var sumWaits FlowWaitsBreakdown
	var allPoints, localPoints, targetPoints []FlowLeadTimePoint
	cancelledOpen := 0
	extAssistedDelivered := 0
	lateExtDeclaredDelivered := 0

	for _, pu := range projected {
		// Compute de-overlapped waits strictly within each unit, then sum across units.
		addFlowWaitsBreakdown(&sumWaits, pu.item.Waits)
		switch pu.item.State {
		case FlowUnitStateIncoming:
			stateCounts.Incoming++
		case FlowUnitStateInProgress:
			stateCounts.InProgress++
		case FlowUnitStateAwaitingDelivery:
			stateCounts.AwaitingDelivery++
		case FlowUnitStateDelivered:
			stateCounts.Delivered++
		case FlowUnitStateCancelled:
			stateCounts.Cancelled++
			if pu.item.AccountingCancelledOpen {
				cancelledOpen++
			}
		}
		stateCounts.Total++
		if pu.item.AgeMS != nil {
			wipAgeAcc.addKnown(*pu.item.AgeMS)
		}
		if pu.item.WaitToStartMS != nil {
			waitStartAcc.addKnown(*pu.item.WaitToStartMS)
		}
		if pu.deliveredInWindow && pu.leadPoint != nil {
			tp.Total++
			if pu.unit.Boundary == domain.FlowBoundaryLocalAcceptance {
				tp.LocalAcceptance++
				localPoints = append(localPoints, *pu.leadPoint)
			} else {
				tp.TargetBranch++
				targetPoints = append(targetPoints, *pu.leadPoint)
			}
			if pu.leadPoint.ExternalAssist {
				tp.ExternalAssisted++
				extAssistedDelivered++
				if pu.item.LateExternalDeclared {
					lateExtDeclaredDelivered++
				}
			}
			allPoints = append(allPoints, *pu.leadPoint)
		}
	}

	deliveredUnitsAtCutoff := make(map[string]bool, len(projected))
	for _, pu := range projected {
		if pu.item.State == FlowUnitStateDelivered {
			deliveredUnitsAtCutoff[pu.unit.ID] = true
		}
	}
	autonomy := buildFlowAutonomySummary(ds, deliveredUnitsAtCutoff, tp.Total, extAssistedDelivered, lateExtDeclaredDelivered, w)
	linkedTurns, linkedReviews := linkedTurnsAndReviews(ds)

	return FlowSummary{
		Throughput: tp,
		LeadTime: FlowLeadTimeByBoundary{
			All:             buildLeadTimeDistribution(allPoints),
			LocalAcceptance: buildLeadTimeDistribution(localPoints),
			TargetBranch:    buildLeadTimeDistribution(targetPoints),
		},
		WIP:                   stateCounts.InProgress + stateCounts.AwaitingDelivery,
		StateCounts:           stateCounts,
		OpenWIPAgeMS:          wipAgeAcc.summary(),
		WaitToStartMS:         waitStartAcc.summary(),
		Waits:                 sumWaits,
		Autonomy:              autonomy,
		Usage:                 buildUsage(linkedTurns, w),
		ReviewTelemetry:       buildReviewTelemetryCoverage(linkedReviews, w, true),
		UnlinkedRequests:      len(unlinked),
		CancelledOpenRequests: cancelledOpen,
	}
}

func linkedTurnsAndReviews(ds flowProjectDataset) ([]loadedTurn, []loadedReview) {
	var turns []loadedTurn
	for _, t := range ds.metrics.turns {
		if _, ok := ds.attemptByRQ[t.RequestID]; ok {
			turns = append(turns, t)
		}
	}
	var reviews []loadedReview
	for reqID, revs := range ds.metrics.reviews {
		if _, ok := ds.attemptByRQ[reqID]; ok {
			reviews = append(reviews, revs...)
		}
	}
	return turns, reviews
}

func buildLeadTimeDistribution(points []FlowLeadTimePoint) FlowLeadTimeDistribution {
	sorted := append([]FlowLeadTimePoint(nil), points...)
	slices.SortStableFunc(sorted, func(a, b FlowLeadTimePoint) int {
		if cmp := compareRFC3339Instants(a.DeliveredAt, b.DeliveredAt); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.UnitID, b.UnitID)
	})
	if len(sorted) == 0 {
		return FlowLeadTimeDistribution{Points: []FlowLeadTimePoint{}}
	}
	vals := make([]int64, len(sorted))
	for i, p := range sorted {
		vals[i] = p.LeadTimeMS
	}
	slices.Sort(vals)
	minVal, maxVal := vals[0], vals[len(vals)-1]
	var med float64
	mid := len(vals) / 2
	if len(vals)%2 == 1 {
		med = float64(vals[mid])
	} else {
		med = float64(vals[mid-1]+vals[mid]) / 2.0
	}
	return FlowLeadTimeDistribution{
		Count:    len(sorted),
		MedianMS: &med,
		MinMS:    &minVal,
		MaxMS:    &maxVal,
		Points:   sorted,
	}
}

func buildFlowAutonomySummary(ds flowProjectDataset, deliveredUnitsAtCutoff map[string]bool, deliveredTotal, extAssistedDelivered, lateExtDeclared int, w resolvedWindow) FlowAutonomySummary {
	var out FlowAutonomySummary
	out.DeliveredUnitsInWindow = deliveredTotal
	out.ExternalAssistedDeliveredUnits = extAssistedDelivered
	out.LateExternalDeclarationDelivered = lateExtDeclared
	if deliveredTotal > 0 {
		r := float64(extAssistedDelivered) / float64(deliveredTotal)
		out.ExternalAssistedRate = &r
	}

	for _, req := range ds.metrics.requests {
		att, linked := ds.attemptByRQ[req.ID]
		if !linked || !w.containsTime(req.CreatedAt) {
			continue
		}
		out.LinkedRequestsCreated++
		hasInterv, hasHuman, hasInit, hasUnk := classifyRequestInterventions(ds, req, deliveredUnitsAtCutoff[att.UnitID], w)
		if hasHuman {
			out.RequestsWithHuman++
		}
		if hasInit {
			out.RequestsWithInitiatorAgent++
		}
		if hasUnk {
			out.RequestsWithUnknownResponder++
		}
		st := requestStateAtCutoff(req, w)
		switch st {
		case "done":
			if !hasInterv {
				out.AutonomousAccepted++
			} else {
				out.AcceptedWithIntervention++
			}
		case domain.RequestClosedExternal:
			out.ClosedExternal++
		default:
			out.NotCompleted++
		}
	}
	if out.LinkedRequestsCreated > 0 {
		r := float64(out.AutonomousAccepted) / float64(out.LinkedRequestsCreated)
		out.AutonomousRate = &r
	}
	return out
}

func hasRequestOwnerPolicyInterventionAt(ds flowProjectDataset, reqID string, w resolvedWindow) bool {
	for _, ar := range ds.metrics.acceptanceRuns[reqID] {
		if ar.RequestedBy == domain.RequestOwner && w.beforeEnd(ar.CreatedAt) {
			return true
		}
	}
	for _, aw := range ds.metrics.acceptanceWaivers[reqID] {
		if w.beforeEnd(aw.CreatedAt) {
			return true
		}
	}
	for _, ev := range ds.planEvents[reqID] {
		if (ev.Kind == domain.RequestEventPlanApproved || ev.Kind == domain.RequestEventPlanRevisionRequested || ev.Kind == domain.RequestEventPlanRejected) &&
			w.beforeEnd(ev.At) {
			return true
		}
	}
	return false
}

func classifyRequestInterventions(ds flowProjectDataset, req loadedRequest, unitDeliveredAtCutoff bool, w resolvedWindow) (hasInterv, hasHuman, hasInit, hasUnk bool) {
	markSource := func(src domain.ExternalAssistanceSource) {
		switch src {
		case domain.ExternalAssistanceHuman:
			hasHuman = true
		case domain.ExternalAssistanceInitiatorAgent:
			hasInit = true
		default:
			hasUnk = true
		}
	}
	for _, d := range ds.metrics.decisions[req.ID] {
		if !w.beforeEnd(d.CreatedAt) {
			continue
		}
		hasInterv = true
		if d.Answered && d.AnsweredAt != nil && w.beforeEnd(*d.AnsweredAt) {
			markSource(d.ResponderKind)
		} else {
			hasUnk = true
		}
	}
	for _, m := range ds.metrics.messages[req.ID] {
		if m.Author == domain.RequestOwner && w.beforeEnd(m.CreatedAt) {
			hasInterv = true
			markSource(m.ResponderKind)
		}
	}
	if requestHadBlockAt(ds, req.ID, w) {
		hasInterv = true
	}
	if hasRequestOwnerPolicyInterventionAt(ds, req.ID, w) {
		hasInterv = true
		hasUnk = true
	}
	if ec, ok := ds.metrics.externalCompletions[req.ID]; ok && externalCompletionVisibleAt(ec, unitDeliveredAtCutoff, w) {
		hasInterv = true
		markSource(ec.AssistanceSource)
	}
	return hasInterv, hasHuman, hasInit, hasUnk
}

func requestHadBlockAt(ds flowProjectDataset, reqID string, w resolvedWindow) bool {
	for _, ev := range ds.metrics.blockEvents[reqID] {
		if ev.Participant != "" && w.beforeEnd(ev.OccurredAt) {
			return true
		}
	}
	for _, t := range ds.metrics.turns {
		if t.RequestID == reqID && t.Blocked && w.beforeEnd(t.ClaimedAt) {
			return true
		}
	}
	return false
}

// resolveCivilDateStart returns the earliest valid instant on civil date (y,m,d)
// in loc, or ok=false if that civil date was completely skipped by a timezone
// transition (e.g. Pacific/Apia 2011-12-30).
func resolveCivilDateStart(y int, m time.Month, d int, loc *time.Location) (time.Time, bool) {
	cand := time.Date(y, m, d, 0, 0, 0, 0, loc)
	if cand.Year() == y && cand.Month() == m && cand.Day() == d {
		return cand, true
	}
	// Midnight fell in a DST spring-forward gap or skipped date: probe hour/minute forward.
	for hour := range 24 {
		c := time.Date(y, m, d, hour, 0, 0, 0, loc)
		if c.Year() == y && c.Month() == m && c.Day() == d {
			// Walk back minute-by-minute within the preceding hour to find exact transition instant.
			best := c
			for step := 1; step <= 60; step++ {
				prev := best.Add(-time.Minute)
				if prev.Year() == y && prev.Month() == m && prev.Day() == d {
					best = prev
				} else {
					break
				}
			}
			return best, true
		}
	}
	return time.Time{}, false
}

func nextValidCivilStart(civilUTC time.Time, stepDays int, loc *time.Location, afterUTC time.Time) (time.Time, time.Time) {
	nextCivil := civilUTC.AddDate(0, 0, stepDays)
	for range 14 {
		if ts, ok := resolveCivilDateStart(nextCivil.Year(), nextCivil.Month(), nextCivil.Day(), loc); ok && ts.UTC().After(afterUTC) {
			return nextCivil, ts
		}
		nextCivil = nextCivil.AddDate(0, 0, 1)
	}
	return nextCivil, afterUTC.Add(time.Duration(stepDays) * 24 * time.Hour).In(loc)
}

func buildFlowSeries(ds flowProjectDataset, projected []projectedUnit, bucket string, w resolvedWindow) []FlowSeriesBucket {
	loc := ds.loc
	fromLocal := w.from.In(loc)
	civilUTC := time.Date(fromLocal.Year(), fromLocal.Month(), fromLocal.Day(), 0, 0, 0, 0, time.UTC)
	stepDays := 1
	if bucket == FlowBucketWeek {
		offset := (int(civilUTC.Weekday()) + 6) % 7
		civilUTC = civilUTC.AddDate(0, 0, -offset)
		stepDays = 7
	}
	curStart, ok := resolveCivilDateStart(civilUTC.Year(), civilUTC.Month(), civilUTC.Day(), loc)
	if !ok {
		civilUTC, curStart = nextValidCivilStart(civilUTC, 1, loc, w.from.Add(-48*time.Hour))
	}

	series := []FlowSeriesBucket{}
	for len(series) <= MaxFlowWindowDays+2 && (curStart.UTC().Before(w.endAt) || (len(series) == 0 && curStart.UTC().Equal(w.endAt))) {
		nextCivil, nextStart := nextValidCivilStart(civilUTC, stepDays, loc, curStart.UTC())
		series = append(series, buildFlowSeriesBucket(ds, projected, civilUTC.Format("2006-01-02"), curStart, nextStart, w))
		civilUTC = nextCivil
		curStart = nextStart
	}
	return series
}

func buildFlowSeriesBucket(ds flowProjectDataset, projected []projectedUnit, label string, curStart, nextStart time.Time, w resolvedWindow) FlowSeriesBucket {
	bStartUTC := curStart.UTC()
	bEndUTC := nextStart.UTC()
	partial := bStartUTC.Before(*w.from) || bEndUTC.After(w.endAt)

	effStart := bStartUTC
	if effStart.Before(*w.from) {
		effStart = *w.from
	}
	effEnd := bEndUTC
	effStrict := true
	if !effEnd.Before(w.endAt) {
		effEnd = w.endAt
		effStrict = w.strictEnd
	}
	return FlowSeriesBucket{
		Label:      label,
		Start:      effStart.Format(time.RFC3339Nano),
		End:        effEnd.Format(time.RFC3339Nano),
		Partial:    partial,
		Throughput: countBucketThroughput(projected, effStart, effEnd, effStrict),
		CFD:        countBucketCFD(ds, effEnd, effStrict, w.asOf),
	}
}

func countBucketThroughput(projected []projectedUnit, effStart, effEnd time.Time, effStrict bool) FlowBucketThroughput {
	var tp FlowBucketThroughput
	for _, pu := range projected {
		if !pu.deliveredInWindow || pu.leadPoint == nil || pu.unit.DeliveredAt == nil {
			continue
		}
		d := *pu.unit.DeliveredAt
		if d.Before(effStart) || (effStrict && !d.Before(effEnd)) || (!effStrict && d.After(effEnd)) {
			continue
		}
		tp.Total++
		if pu.unit.Boundary == domain.FlowBoundaryLocalAcceptance {
			tp.LocalAcceptance++
		} else {
			tp.TargetBranch++
		}
		if pu.leadPoint.ExternalAssist {
			tp.ExternalAssisted++
		}
	}
	return tp
}

func countBucketCFD(ds flowProjectDataset, effEnd time.Time, effStrict bool, asOf time.Time) FlowCFDCounts {
	var cfd FlowCFDCounts
	for _, u := range ds.units {
		if !cutoffBefore(u.ArrivedAt, effEnd, effStrict) {
			continue
		}
		st, _, _, _, _, _ := unitStateAt(ds, u, effEnd, effStrict, asOf)
		switch st {
		case FlowUnitStateIncoming:
			cfd.Incoming++
		case FlowUnitStateInProgress:
			cfd.InProgress++
		case FlowUnitStateAwaitingDelivery:
			cfd.AwaitingDelivery++
		case FlowUnitStateDelivered:
			cfd.Delivered++
		case FlowUnitStateCancelled:
			cfd.Cancelled++
		}
		cfd.Total++
	}
	return cfd
}

func flowListSortKey(kind string, it FlowUnitListItem) string {
	if kind == FlowListDelivered && it.DeliveredAt != nil {
		return *it.DeliveredAt
	}
	if kind == FlowListCancelled && it.CancelledAt != nil {
		return *it.CancelledAt
	}
	if (kind == FlowListWIP || kind == FlowListAwaitingDelivery) && it.CommittedAt != nil {
		return *it.CommittedAt
	}
	return it.ArrivedAt
}

func buildFlowListPage(projectID, snapshotID, kind string, projected []projectedUnit, unlinked []FlowUnlinkedRequestItem, after string, limit int) (FlowListPage, error) {
	var cur *flowCursorToken
	var curTime time.Time
	if after != "" {
		decoded, ts, err := decodeFlowCursor(after, projectID, snapshotID, kind)
		if err != nil {
			return FlowListPage{}, err
		}
		cur = &decoded
		curTime = ts
	}
	if kind == FlowListUnlinked {
		return paginateUnlinked(projectID, snapshotID, unlinked, cur, curTime, limit)
	}
	filtered := make([]FlowUnitListItem, 0, len(projected))
	for _, pu := range projected {
		if matchesFlowListKind(kind, pu) {
			filtered = append(filtered, pu.item)
		}
	}
	slices.SortStableFunc(filtered, func(a, b FlowUnitListItem) int {
		if cmp := compareRFC3339Instants(flowListSortKey(kind, a), flowListSortKey(kind, b)); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.UnitID, b.UnitID)
	})
	return sliceFlowUnitPage(projectID, snapshotID, kind, filtered, cur, curTime, limit)
}

func sliceFlowUnitPage(projectID, snapshotID, kind string, filtered []FlowUnitListItem, cur *flowCursorToken, curTime time.Time, limit int) (FlowListPage, error) {
	startIdx := 0
	if cur != nil {
		for startIdx < len(filtered) {
			kt, err := parseRequiredRFC3339(flowListSortKey(kind, filtered[startIdx]))
			if err == nil && (kt.After(curTime) || (kt.Equal(curTime) && filtered[startIdx].UnitID > cur.ID)) {
				break
			}
			startIdx++
		}
	}
	endIdx := min(len(filtered), startIdx+limit)
	pageItems := filtered[startIdx:endIdx]
	var nextCursor *string
	if endIdx < len(filtered) && len(pageItems) > 0 {
		last := pageItems[len(pageItems)-1]
		enc, err := encodeFlowCursor(flowCursorToken{Project: projectID, Snapshot: snapshotID, List: kind, Time: flowListSortKey(kind, last), ID: last.UnitID})
		if err != nil {
			return FlowListPage{}, err
		}
		nextCursor = &enc
	}
	return FlowListPage{
		Kind:       kind,
		Total:      len(filtered),
		Limit:      limit,
		NextCursor: nextCursor,
		Items:      pageItems,
	}, nil
}

func matchesFlowListKind(kind string, pu projectedUnit) bool {
	switch kind {
	case FlowListDelivered:
		return pu.deliveredInWindow
	case FlowListWIP:
		return pu.item.State == FlowUnitStateInProgress || pu.item.State == FlowUnitStateAwaitingDelivery
	case FlowListIncoming:
		return pu.item.State == FlowUnitStateIncoming
	case FlowListAwaitingDelivery:
		return pu.item.State == FlowUnitStateAwaitingDelivery
	case FlowListCancelled:
		return pu.item.State == FlowUnitStateCancelled
	case FlowListAll:
		return true
	default:
		return false
	}
}

func paginateUnlinked(projectID, snapshotID string, unlinked []FlowUnlinkedRequestItem, cur *flowCursorToken, curTime time.Time, limit int) (FlowListPage, error) {
	total := len(unlinked)
	startIdx := 0
	if cur != nil {
		for startIdx < len(unlinked) {
			kt, err := parseRequiredRFC3339(unlinked[startIdx].CreatedAt)
			if err == nil && (kt.After(curTime) || (kt.Equal(curTime) && unlinked[startIdx].RequestID > cur.ID)) {
				break
			}
			startIdx++
		}
	}
	endIdx := min(len(unlinked), startIdx+limit)
	pageItems := unlinked[startIdx:endIdx]
	var nextCursor *string
	if endIdx < len(unlinked) && len(pageItems) > 0 {
		last := pageItems[len(pageItems)-1]
		enc, err := encodeFlowCursor(flowCursorToken{Project: projectID, Snapshot: snapshotID, List: FlowListUnlinked, Time: last.CreatedAt, ID: last.RequestID})
		if err != nil {
			return FlowListPage{}, err
		}
		nextCursor = &enc
	}
	return FlowListPage{
		Kind:             FlowListUnlinked,
		Total:            total,
		Limit:            limit,
		NextCursor:       nextCursor,
		UnlinkedRequests: pageItems,
	}, nil
}
