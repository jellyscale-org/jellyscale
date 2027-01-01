package playback

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/people"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// Readiness scope, severity, and category constants.
const (
	ReadinessScopeAll     = "all"
	ReadinessScopeLibrary = "library"
	ReadinessScopeCluster = "cluster"

	ReadinessSeverityError = "error"
	ReadinessSeverityWarn  = "warn"
	ReadinessSeverityInfo  = "info"

	// Intrinsic file, container, and track issue categories.
	CatDiscUnsupported         = "disc-unsupported"
	CatFileUnreadable          = "file-unreadable"
	CatCopyMissingOrHeld       = "copy-missing-or-held"
	CatRememberedFault         = "remembered-conversion-fault"
	CatDVNoBaseLayer           = "dv-no-base-layer"
	CatDVP7FEL                 = "dv-p7-fel"
	CatDVP7Unclassified        = "dv-p7-unclassified"
	CatNoKeyframeIndex         = "no-keyframe-index"
	CatKeyframeIndexWithdrawn  = "keyframe-index-withdrawn"
	CatLosslessForcedConvert   = "lossless-audio-forced-convert"
	CatCuelessBitmapSubtitles  = "cueless-bitmap-subtitles"
	CatMP4EmptyEditRepackage   = "mp4-empty-edit-repackage"
	CatUnusableBesideTracks    = "unusable-beside-tracks"
	CatReadingPendingUnchecked = "reading-pending-or-unchecked"

	// Structural cluster limit categories.
	CatClusterNoWorker       = "cluster-no-worker"
	CatVersionMismatch       = "version-mismatch"
	CatStoreMismatch         = "store-mismatch"
	CatClusterTooSlowTonemap = "cluster-too-slow-for-tonemap"
	CatClusterTooSlowEncode  = "cluster-too-slow-for-reencode"
	CatClusterMemoryShort    = "cluster-memory-short"
	CatClusterScratchShort   = "cluster-scratch-short"
	CatPreparedPending       = "prepared-pending"

	defaultReadinessBatchSize = 500
)

var knownReadinessCategories = []string{
	CatDiscUnsupported,
	CatFileUnreadable,
	CatCopyMissingOrHeld,
	CatRememberedFault,
	CatDVNoBaseLayer,
	CatDVP7FEL,
	CatDVP7Unclassified,
	CatNoKeyframeIndex,
	CatKeyframeIndexWithdrawn,
	CatLosslessForcedConvert,
	CatCuelessBitmapSubtitles,
	CatMP4EmptyEditRepackage,
	CatUnusableBesideTracks,
	CatReadingPendingUnchecked,
	CatClusterNoWorker,
	CatVersionMismatch,
	CatStoreMismatch,
	CatClusterTooSlowTonemap,
	CatClusterTooSlowEncode,
	CatClusterMemoryShort,
	CatClusterScratchShort,
	CatPreparedPending,
}

// KnownReadinessCategories returns a copy of all valid readiness category codes.
func KnownReadinessCategories() []string {
	return slices.Clone(knownReadinessCategories)
}

// IsKnownReadinessCategory reports whether category is a recognized readiness
// category code (case-insensitive).
func IsKnownReadinessCategory(category string) bool {
	return slices.Contains(knownReadinessCategories, strings.ToLower(strings.TrimSpace(category)))
}

// ReadinessOptions configures an on-demand library playback-readiness audit.
type ReadinessOptions struct {
	Profiles    []ReadinessProfile
	Location    string
	Scope       string // all, library, or cluster.
	MinSeverity string // "", info, warn, or error.
	Categories  []string
	Prepare     []string // Configured 1080p SDR prepared locations.
	PrepareHDR  []string // Configured 4K HDR prepared locations.
	BatchSize   int
	Now         func() time.Time
}

// ReadinessReport separates transient cluster and background state from
// intrinsic library issues, per-profile compatibility counts, and structural
// cluster limits.
type ReadinessReport struct {
	GeneratedAt       time.Time                 `json:"generatedAt"`
	Scope             string                    `json:"scope"`
	Location          string                    `json:"location,omitempty"`
	ItemsScanned      int                       `json:"itemsScanned"`
	VersionsEvaluated int                       `json:"versionsEvaluated"`
	CopiesEvaluated   int                       `json:"copiesEvaluated"`
	Transient         ReadinessTransient        `json:"transient"`
	Profiles          []ReadinessProfileSummary `json:"profiles"`
	Summary           ReadinessSummary          `json:"summary"`
	Findings          []ReadinessFinding        `json:"findings"`
}

// ReadinessTransient reports point-in-time live load and background state that
// never counts as a structural failure or triggers --fail-on exit codes.
type ReadinessTransient struct {
	OutputVersion                 int    `json:"outputVersion"`
	LiveWorkers                   int    `json:"liveWorkers"`
	OtherVersionWorkers           int    `json:"otherVersionWorkers,omitempty"`
	WorkerVersions                []int  `json:"workerVersions,omitempty"`
	StoreMismatch                 string `json:"storeMismatch,omitempty"`
	BusyWorkers                   int    `json:"busyWorkers"`
	RunningViewerJobs             int    `json:"runningViewerJobs"`
	QueuedViewerJobs              int    `json:"queuedViewerJobs"`
	RunningHelperJobs             int    `json:"runningHelperJobs"`
	RunningPrepareJobs            int    `json:"runningPrepareJobs"`
	JoiningWorkers                int    `json:"joiningWorkers"`
	UnconfirmedRehearsalWorkers   int    `json:"unconfirmedRehearsalWorkers"`
	GPUWorkers                    int    `json:"gpuWorkers"`
	HardwareEncodeWorkers         int    `json:"hardwareEncodeWorkers"`
	SlowCooldownSpecs             int    `json:"slowCooldownSpecs"`
	SubtitleJobsQueued            int    `json:"subtitleJobsQueued"`
	SubtitleJobsRunning           int    `json:"subtitleJobsRunning"`
	SubtitleJobsFailed            int    `json:"subtitleJobsFailed"`
	SubtitleJobsFailedPermanent   int    `json:"subtitleJobsFailedPermanent"`
	PendingDVBackfillReadings     int    `json:"pendingDVBackfillReadings"`
	PendingSubtitleBackfillCopies int    `json:"pendingSubtitleBackfillCopies"`
	LatestScanID                  int64  `json:"latestScanId,omitempty"`
	LatestScanState               string `json:"latestScanState,omitempty"`
	LatestScanNotesCount          int    `json:"latestScanNotesCount"`
}

// ReadinessProfileSummary summarizes how inspected versions reach one Device
// profile on an idle cluster.
type ReadinessProfileSummary struct {
	Profile             string `json:"profile"`
	TotalVersions       int    `json:"totalVersions"`
	DirectPlay          int    `json:"directPlay"`
	Remux               int    `json:"remux"`
	AudioConvert        int    `json:"audioConvert"`
	PreparedReady       int    `json:"preparedReady"`
	LiveReencode        int    `json:"liveReencode"`
	LiveReencodeGPU     int    `json:"liveReencodeGPU"`
	LiveReencodeCPU     int    `json:"liveReencodeCPU"`
	LiveReencodeBlocked int    `json:"liveReencodeBlocked"`
	Unplayable          int    `json:"unplayable"`
}

// ReadinessSummary aggregates finding counts across matching findings before
// display truncation.
type ReadinessSummary struct {
	Total      int            `json:"total"`
	Errors     int            `json:"errors"`
	Warnings   int            `json:"warnings"`
	Info       int            `json:"info"`
	ByCategory map[string]int `json:"byCategory"`
}

// ReadinessFinding describes one intrinsic library or structural cluster issue.
type ReadinessFinding struct {
	Scope     string   `json:"scope"` // library or cluster.
	Category  string   `json:"category"`
	Severity  string   `json:"severity"` // error, warn, or info.
	ItemID    string   `json:"itemId,omitempty"`
	Title     string   `json:"title,omitempty"`
	Year      *int     `json:"year,omitempty"`
	VersionID string   `json:"versionId,omitempty"`
	CopyID    string   `json:"copyId,omitempty"`
	Location  string   `json:"location,omitempty"`
	Profiles  []string `json:"profiles,omitempty"`
	Summary   string   `json:"summary"`
}

// FailCode returns exit code 2 when any finding meets failOn ("error" or
// "warn"), or 0 otherwise. Transient snapshot fields never trigger exit code 2.
func (r ReadinessReport) FailCode(failOn string) int {
	switch failOn {
	case "", "none":
		return 0
	case ReadinessSeverityError:
		if r.Summary.Errors > 0 {
			return 2
		}
	case ReadinessSeverityWarn:
		if r.Summary.Errors > 0 || r.Summary.Warnings > 0 {
			return 2
		}
	}
	return 0
}

type readinessRow struct {
	copyID            string
	itemID            string
	readingID         string
	location          string
	storeKey          string
	token             string
	size              int64
	state             string
	unchecked         bool
	copyReason        string
	readingState      string
	readingReason     string
	trackListID       string
	container         string
	lengthMs          *int64
	startMs           int64
	pictureStartMs    int64
	videoEnd          *int64
	keyframeState     string
	cueState          string
	droppedKeyframes  bool
	pictureLate       bool
	keyframesCuttable bool
	hasFirstKeyframe  bool
	cueTrackIDs       []int
	readingCurrent    bool
	subtitlesPrepared bool
	imagesPrepared    bool
	tracksRaw         []byte
}

type readinessSideSummary struct {
	total    int
	unusable int
}

type readinessPreparedState struct {
	ready   bool
	evicted bool
}

// Readiness runs a zero-migration, read-only, single-snapshot keyset-paginated
// audit over library and cluster tables. It reads no viewer, account, or
// profile tables, performs no media-store I/O, and queues no background work.
func Readiness(ctx context.Context, pool *pgxpool.Pool, opts ReadinessOptions) (ReadinessReport, error) {
	if opts.Scope == "" {
		opts.Scope = ReadinessScopeAll
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = defaultReadinessBatchSize
	}
	if len(opts.Profiles) == 0 {
		opts.Profiles = BuiltinReadinessProfiles()
	}
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	if len(opts.Categories) > 0 {
		normalized := make([]string, len(opts.Categories))
		for i, c := range opts.Categories {
			lc := strings.ToLower(strings.TrimSpace(c))
			if !slices.Contains(knownReadinessCategories, lc) {
				return ReadinessReport{}, fmt.Errorf("unknown category %q", c)
			}
			normalized[i] = lc
		}
		opts.Categories = normalized
	}
	report := ReadinessReport{
		GeneratedAt: now().UTC(),
		Scope:       opts.Scope,
		Location:    people.Printable(opts.Location),
		Profiles:    make([]ReadinessProfileSummary, len(opts.Profiles)),
		Summary:     ReadinessSummary{ByCategory: map[string]int{}},
		Findings:    []ReadinessFinding{},
	}
	for i, p := range opts.Profiles {
		report.Profiles[i] = ReadinessProfileSummary{Profile: p.Name}
	}

	var snapshot transcode.ClusterSnapshot
	err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		snapshot, err = transcode.ReadClusterSnapshot(ctx, tx, spec.OutputVersion)
		if err != nil {
			return err
		}
		transient, err := readReadinessTransient(ctx, tx, snapshot)
		if err != nil {
			return err
		}
		report.Transient = transient

		if opts.Scope == ReadinessScopeAll || opts.Scope == ReadinessScopeCluster {
			emitClusterHealthFindings(&report, snapshot, opts)
		}

		// Keyset-paginate items inside the same REPEATABLE READ snapshot.
		// Pure Go evaluation per 500-item batch keeps the transaction active
		// and well below idle_in_transaction_session_timeout.
		var afterID *string
		for {
			items, lastID, err := readReadinessItemBatch(ctx, tx, afterID, opts.BatchSize)
			if err != nil {
				return err
			}
			if len(items) == 0 {
				break
			}
			if err := evaluateReadinessBatch(ctx, tx, items, snapshot, opts, &report); err != nil {
				return err
			}
			if len(items) < opts.BatchSize {
				break
			}
			id := lastID
			afterID = &id
		}
		return nil
	})
	if err != nil {
		return ReadinessReport{}, err
	}

	slices.SortFunc(report.Findings, func(a, b ReadinessFinding) int {
		return cmp.Or(
			cmp.Compare(severityRank(b.Severity), severityRank(a.Severity)),
			cmp.Compare(a.Scope, b.Scope),
			cmp.Compare(a.Category, b.Category),
			cmp.Compare(a.Title, b.Title),
			cmp.Compare(a.VersionID, b.VersionID),
			cmp.Compare(a.CopyID, b.CopyID),
		)
	})
	for _, f := range report.Findings {
		report.Summary.Total++
		report.Summary.ByCategory[f.Category]++
		switch f.Severity {
		case ReadinessSeverityError:
			report.Summary.Errors++
		case ReadinessSeverityWarn:
			report.Summary.Warnings++
		default:
			report.Summary.Info++
		}
	}
	return report, nil
}

func readReadinessTransient(ctx context.Context, tx pgx.Tx, snap transcode.ClusterSnapshot) (ReadinessTransient, error) {
	tr := ReadinessTransient{
		OutputVersion:               snap.OutputVersion,
		LiveWorkers:                 snap.LiveWorkerCount,
		OtherVersionWorkers:         snap.OtherVersionWorkers,
		WorkerVersions:              snap.WorkerVersions,
		StoreMismatch:               people.Printable(snap.StoreMismatch),
		BusyWorkers:                 snap.BusyWorkers,
		RunningViewerJobs:           snap.RunningViewerJobs,
		QueuedViewerJobs:            snap.QueuedViewerJobs,
		RunningHelperJobs:           snap.RunningHelperJobs,
		RunningPrepareJobs:          snap.RunningPrepareJobs,
		JoiningWorkers:              snap.JoiningWorkers,
		UnconfirmedRehearsalWorkers: snap.UnconfirmedRehearsal,
		GPUWorkers:                  snap.GPUWorkers,
		HardwareEncodeWorkers:       snap.HardwareEncodeWorkers,
		SlowCooldownSpecs:           snap.SlowCooldownSpecs,
	}
	if err := tx.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE state = 'queued'),
		count(*) FILTER (WHERE state = 'running'),
		count(*) FILTER (WHERE state = 'failed'),
		count(*) FILTER (WHERE state = 'failed' AND permanent)
		FROM subtitle_jobs`).
		Scan(&tr.SubtitleJobsQueued, &tr.SubtitleJobsRunning, &tr.SubtitleJobsFailed, &tr.SubtitleJobsFailedPermanent); err != nil {
		return tr, err
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM readings
		WHERE kind = 'video' AND state = 'read' AND worker IS NULL
		  AND jsonb_typeof(tracks -> 'picture' -> 'dolbyVision') = 'object'
		  AND tracks -> 'picture' -> 'dolbyVision' -> 'profile' = '7'::jsonb
		  AND COALESCE(tracks -> 'picture' -> 'dolbyVision' ->> 'enhancementLayer', '') = ''`).
		Scan(&tr.PendingDVBackfillReadings); err != nil {
		return tr, err
	}
	err := tx.QueryRow(ctx, `SELECT s.id, s.state,
		(SELECT count(*) FROM scan_notes n WHERE n.scan_id = s.id)
		FROM scans s ORDER BY s.id DESC LIMIT 1`).
		Scan(&tr.LatestScanID, &tr.LatestScanState, &tr.LatestScanNotesCount)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return tr, err
	}
	tr.LatestScanState = people.Printable(tr.LatestScanState)
	return tr, nil
}

func emitClusterHealthFindings(report *ReadinessReport, snap transcode.ClusterSnapshot, opts ReadinessOptions) {
	if snap.LiveWorkerCount == 0 {
		if snap.OtherVersionWorkers > 0 {
			addFinding(report, opts, ReadinessFinding{
				Scope:    ReadinessScopeCluster,
				Category: CatVersionMismatch,
				Severity: ReadinessSeverityError,
				Summary: fmt.Sprintf("no live worker matches output version %d (%d worker(s) running version(s) %v)",
					snap.OutputVersion, snap.OtherVersionWorkers, snap.WorkerVersions),
			})
		} else {
			addFinding(report, opts, ReadinessFinding{
				Scope:    ReadinessScopeCluster,
				Category: CatClusterNoWorker,
				Severity: ReadinessSeverityError,
				Summary:  fmt.Sprintf("no live transcode worker is registered for output version %d", snap.OutputVersion),
			})
		}
	}
	if snap.StoreMismatch != "" {
		addFinding(report, opts, ReadinessFinding{
			Scope:    ReadinessScopeCluster,
			Category: CatStoreMismatch,
			Severity: ReadinessSeverityError,
			Summary:  people.Printable(snap.StoreMismatch),
		})
	}
}

type readinessItem struct {
	id   string
	name string
	year *int
}

func readReadinessItemBatch(ctx context.Context, tx pgx.Tx, afterID *string, limit int) ([]readinessItem, string, error) {
	rows, err := tx.Query(ctx, `SELECT i.id::text, i.name, i.year
		FROM items i
		WHERE i.kind IN ('film', 'episode')
		  AND i.hidden_since IS NULL
		  AND i.merged_into IS NULL
		  AND ($1::uuid IS NULL OR i.id > $1::uuid)
		ORDER BY i.id
		LIMIT $2`, afterID, limit)
	if err != nil {
		return nil, "", err
	}
	var items []readinessItem
	var lastID string
	var it readinessItem
	_, err = pgx.ForEachRow(rows, []any{&it.id, &it.name, &it.year}, func() error {
		items = append(items, it)
		lastID = it.id
		it.year = nil
		return nil
	})
	return items, lastID, err
}

const readinessBatchSQL = `SELECT m.id::text, m.item_id::text, COALESCE(m.reading_id::text, ''), m.location, m.store_key, m.object_etag,
		m.size, m.state, m.unchecked, COALESCE(m.reason, ''),
		COALESCE(r.state, ''), COALESCE(r.reason, ''), COALESCE(r.track_list_id::text, ''),
		COALESCE(r.container, ''), r.length_ms, COALESCE(r.start_ms, 0),
		COALESCE(r.picture_start_ms, 0), r.video_end, COALESCE(r.keyframe_state, ''),
		COALESCE(r.cue_state, ''),
		COALESCE(cardinality(r.dropped_keyframes) > 0, false),
		COALESCE(r.picture_start_ms > COALESCE(r.start_ms, 0) + $2,
			CASE WHEN r.keyframes IS NOT NULL AND cardinality(r.keyframes) > 0
				THEN r.keyframes[1] > (COALESCE(r.start_ms, 0) + $2) * 10000
				ELSE false END,
			false),
		CASE WHEN r.keyframe_state = 'read' AND r.video_end IS NOT NULL AND cardinality(r.keyframes) > 0 AND r.video_end > r.keyframes[1] THEN
			(SELECT COALESCE(bool_and(gap <= $3::bigint), false)
			 FROM (
				 SELECT (CASE WHEN next_k IS NULL OR next_k >= r.video_end THEN r.video_end ELSE next_k END) - k AS gap
				 FROM (
					 SELECT k, lead(k) OVER (ORDER BY ord) AS next_k
					 FROM unnest(r.keyframes) WITH ORDINALITY AS t(k, ord)
					 WHERE k < r.video_end
				 ) s
			 ) g)
		ELSE false END,
		(r.keyframe_state = 'read' AND r.video_end IS NOT NULL AND cardinality(r.keyframes) > 0),
		CASE WHEN r.cue_state = 'read' AND jsonb_typeof(r.image_cues) = 'object'
			THEN ARRAY(
				SELECT k::int
				FROM jsonb_object_keys(r.image_cues) AS k
				WHERE k ~ '^[0-9]+$'
				  AND jsonb_typeof(r.image_cues -> k -> 'points') = 'array'
				  AND jsonb_array_length(r.image_cues -> k -> 'points') > 0
				ORDER BY 1
			)
			ELSE '{}'::int[] END,
		COALESCE(m.checked_token = m.object_etag
			AND CASE WHEN r.content_identity <> '' THEN m.content_identity = r.content_identity
				ELSE r.media_source_id = m.id AND r.token = m.object_etag END, false),
		COALESCE(m.subtitles_prepared_etag = m.object_etag, false),
		COALESCE(m.images_prepared_etag = m.object_etag, false),
		r.tracks
	FROM media_sources m
	LEFT JOIN readings r ON r.id = m.reading_id
	WHERE m.item_id = ANY($1::uuid[])
	  AND m.state IN ('present', 'held')
	  AND ($4 = '' OR m.location = $4)
	ORDER BY m.item_id, m.state = 'held', m.added_at, m.id`

const readinessPresentElsewhereSQL = `SELECT DISTINCT item_id::text
	FROM media_sources
	WHERE item_id = ANY($1::uuid[]) AND state = 'present' AND NOT missing`

func evaluateReadinessBatch(ctx context.Context, tx pgx.Tx, items []readinessItem, snap transcode.ClusterSnapshot, opts ReadinessOptions, report *ReadinessReport) error {
	itemIDs := make([]string, len(items))
	byItem := make(map[string]readinessItem, len(items))
	for i, it := range items {
		itemIDs[i] = it.id
		byItem[it.id] = it
	}

	rows, err := tx.Query(ctx, readinessBatchSQL,
		itemIDs, int64(100), int64(spec.MaxCopySegment), opts.Location)
	if err != nil {
		return err
	}

	var batchRows []readinessRow
	copyIDs := []string{}
	sourceIDs := []string{}
	byItemRows := map[string][]readinessRow{}
	var r readinessRow
	_, err = pgx.ForEachRow(rows, []any{
		&r.copyID, &r.itemID, &r.readingID, &r.location, &r.storeKey, &r.token,
		&r.size, &r.state, &r.unchecked, &r.copyReason,
		&r.readingState, &r.readingReason, &r.trackListID,
		&r.container, &r.lengthMs, &r.startMs,
		&r.pictureStartMs, &r.videoEnd, &r.keyframeState,
		&r.cueState, &r.droppedKeyframes, &r.pictureLate,
		&r.keyframesCuttable, &r.hasFirstKeyframe, &r.cueTrackIDs,
		&r.readingCurrent, &r.subtitlesPrepared, &r.imagesPrepared, &r.tracksRaw,
	}, func() error {
		row := r
		row.cueTrackIDs = slices.Clone(r.cueTrackIDs)
		row.tracksRaw = slices.Clone(r.tracksRaw)
		if r.lengthMs != nil {
			v := *r.lengthMs
			row.lengthMs = &v
		}
		if r.videoEnd != nil {
			v := *r.videoEnd
			row.videoEnd = &v
		}
		batchRows = append(batchRows, row)
		byItemRows[row.itemID] = append(byItemRows[row.itemID], row)
		copyIDs = append(copyIDs, row.copyID)
		sourceIDs = append(sourceIDs, compact(row.copyID))
		r.lengthMs, r.videoEnd, r.cueTrackIDs, r.tracksRaw = nil, nil, nil, nil
		return nil
	})
	if err != nil {
		return err
	}
	if len(batchRows) == 0 {
		return nil
	}

	sideMap, err := readReadinessSides(ctx, tx, copyIDs)
	if err != nil {
		return err
	}
	copyFaults, err := readReadinessCopyFaults(ctx, tx, copyIDs)
	if err != nil {
		return err
	}
	stalls, err := readReadinessStalls(ctx, tx, copyIDs)
	if err != nil {
		return err
	}
	preparedMap, err := readReadinessPrepared(ctx, tx, sourceIDs)
	if err != nil {
		return err
	}

	presentElsewhere := map[string]bool{}
	if opts.Location != "" {
		var heldOnlyIDs []string
		for _, it := range items {
			itemRows := byItemRows[it.id]
			if len(itemRows) == 0 {
				continue
			}
			if !slices.ContainsFunc(itemRows, func(row readinessRow) bool { return row.state == "present" }) {
				heldOnlyIDs = append(heldOnlyIDs, it.id)
			}
		}
		if len(heldOnlyIDs) > 0 {
			elsewhereRows, err := tx.Query(ctx, readinessPresentElsewhereSQL, heldOnlyIDs)
			if err != nil {
				return err
			}
			var id string
			if _, err := pgx.ForEachRow(elsewhereRows, []any{&id}, func() error {
				presentElsewhere[id] = true
				return nil
			}); err != nil {
				return err
			}
		}
	}

	for _, it := range items {
		rows := byItemRows[it.id]
		if len(rows) == 0 {
			continue
		}
		report.ItemsScanned++
		report.CopiesEvaluated += len(rows)
		hasPresent := presentElsewhere[it.id] || slices.ContainsFunc(rows, func(row readinessRow) bool { return row.state == "present" })
		evaluateItemReadiness(it, rows, hasPresent, sideMap, copyFaults, stalls, preparedMap, snap, opts, report)
	}
	return nil
}

func readReadinessSides(ctx context.Context, tx pgx.Tx, copyIDs []string) (map[string]readinessSideSummary, error) {
	rows, err := tx.Query(ctx, `SELECT s.media_source_id::text,
			count(*)::int,
			count(*) FILTER (WHERE s.checked_token IS NULL OR r.state IS DISTINCT FROM 'read')::int
		FROM side_files s
		LEFT JOIN readings r ON r.id = s.reading_id
		WHERE s.media_source_id = ANY($1::uuid[])
		GROUP BY s.media_source_id`, copyIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]readinessSideSummary)
	var id string
	var s readinessSideSummary
	_, err = pgx.ForEachRow(rows, []any{&id, &s.total, &s.unusable}, func() error {
		out[id] = s
		return nil
	})
	return out, err
}

func readReadinessCopyFaults(ctx context.Context, db interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, copyIDs []string) (map[string]string, error) {
	rows, err := db.Query(ctx, `SELECT copy_id::text, token, failure
		FROM copy_failures
		WHERE copy_id = ANY($1::uuid[])
		  AND attempts >= $2
		  AND failed_at > now() - make_interval(secs => $3)`,
		copyIDs, transcode.FilmAttempts, transcode.FilmRefusal.Seconds())
	if err != nil {
		return nil, err
	}
	out := make(map[string]string)
	var id, token, failure string
	_, err = pgx.ForEachRow(rows, []any{&id, &token, &failure}, func() error {
		out[id+"\x00"+token] = failure
		return nil
	})
	return out, err
}

func readReadinessStalls(ctx context.Context, tx pgx.Tx, copyIDs []string) (map[string]int, error) {
	rows, err := tx.Query(ctx, `SELECT copy_id::text, token, count(*)::int
		FROM conversion_stalls
		WHERE copy_id = ANY($1::uuid[])
		  AND attempts >= $2
		GROUP BY copy_id, token`, copyIDs, transcode.StallAttempts)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int)
	var id, token string
	var places int
	_, err = pgx.ForEachRow(rows, []any{&id, &token, &places}, func() error {
		out[id+"\x00"+token] = places
		return nil
	})
	return out, err
}

func readReadinessPrepared(ctx context.Context, tx pgx.Tx, sourceIDs []string) (map[string]readinessPreparedState, error) {
	rows, err := tx.Query(ctx, `SELECT p.spec_hash,
			(p.ready_at IS NOT NULL AND p.evicted_at IS NULL AND p.kept_at > '-infinity' AND p.generation = COALESCE(sg.generation, 0)),
			(p.evicted_at IS NOT NULL)
		FROM prepared_renditions p
		LEFT JOIN spec_generations sg ON sg.spec_hash = p.spec_hash
		WHERE p.source_id = ANY($1::text[])`, sourceIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]readinessPreparedState)
	var hash string
	var st readinessPreparedState
	_, err = pgx.ForEachRow(rows, []any{&hash, &st.ready, &st.evicted}, func() error {
		out[hash] = st
		return nil
	})
	return out, err
}

func evaluateItemReadiness(
	it readinessItem,
	rows []readinessRow,
	itemHasPresent bool,
	sideMap map[string]readinessSideSummary,
	copyFaults map[string]string,
	stalls map[string]int,
	preparedMap map[string]readinessPreparedState,
	snap transcode.ClusterSnapshot,
	opts ReadinessOptions,
	report *ReadinessReport,
) {
	title := people.Printable(it.name)
	seenVersion := map[string]bool{}

	for _, row := range rows {
		loc := people.Printable(row.location)
		key := people.Printable(row.storeKey)
		if row.state == "held" {
			sev := ReadinessSeverityWarn
			if !itemHasPresent {
				sev = ReadinessSeverityError
			}
			addFinding(report, opts, ReadinessFinding{
				Scope:     ReadinessScopeLibrary,
				Category:  CatCopyMissingOrHeld,
				Severity:  sev,
				ItemID:    it.id,
				Title:     title,
				Year:      it.year,
				VersionID: row.readingID,
				CopyID:    row.copyID,
				Location:  loc,
				Summary:   fmt.Sprintf("copy %s is missing or held", key),
			})
			continue
		}

		// Remembered conversion faults apply per copy revision.
		faultKey := row.copyID + "\x00" + row.token
		if why, ok := copyFaults[faultKey]; ok {
			addFinding(report, opts, ReadinessFinding{
				Scope:     ReadinessScopeLibrary,
				Category:  CatRememberedFault,
				Severity:  ReadinessSeverityError,
				ItemID:    it.id,
				Title:     title,
				Year:      it.year,
				VersionID: row.readingID,
				CopyID:    row.copyID,
				Location:  loc,
				Summary:   people.Printable(fmt.Sprintf("copy %s has remembered conversion failures: %s", key, why)),
			})
		} else if places := stalls[faultKey]; places > 0 {
			addFinding(report, opts, ReadinessFinding{
				Scope:     ReadinessScopeLibrary,
				Category:  CatRememberedFault,
				Severity:  ReadinessSeverityError,
				ItemID:    it.id,
				Title:     title,
				Year:      it.year,
				VersionID: row.readingID,
				CopyID:    row.copyID,
				Location:  loc,
				Summary:   fmt.Sprintf("copy %s stalled repeatedly at %d place(s)", key, places),
			})
		}

		// Unusable side files.
		if side, ok := sideMap[row.copyID]; ok && side.unusable > 0 {
			addFinding(report, opts, ReadinessFinding{
				Scope:     ReadinessScopeLibrary,
				Category:  CatUnusableBesideTracks,
				Severity:  ReadinessSeverityWarn,
				ItemID:    it.id,
				Title:     title,
				Year:      it.year,
				VersionID: row.readingID,
				CopyID:    row.copyID,
				Location:  loc,
				Summary:   fmt.Sprintf("%d of %d side file(s) on %s are unchecked or unreadable", side.unusable, side.total, key),
			})
		}

		// Inspection state gates.
		if row.readingID == "" || row.unchecked || !row.readingCurrent || row.readingState == "waiting" {
			addFinding(report, opts, ReadinessFinding{
				Scope:     ReadinessScopeLibrary,
				Category:  CatReadingPendingUnchecked,
				Severity:  ReadinessSeverityInfo,
				ItemID:    it.id,
				Title:     title,
				Year:      it.year,
				VersionID: row.readingID,
				CopyID:    row.copyID,
				Location:  loc,
				Summary:   fmt.Sprintf("copy %s is waiting to be checked or read", key),
			})
			continue
		}
		if row.readingState == "unsupported" {
			addFinding(report, opts, ReadinessFinding{
				Scope:     ReadinessScopeLibrary,
				Category:  CatDiscUnsupported,
				Severity:  ReadinessSeverityError,
				ItemID:    it.id,
				Title:     title,
				Year:      it.year,
				VersionID: row.readingID,
				CopyID:    row.copyID,
				Location:  loc,
				Summary:   fmt.Sprintf("%s is a disc image or folder; remux to MKV without re-encoding", key),
			})
			continue
		}
		if row.readingState == "failed" || (row.copyReason != "" && row.readingState != "read") {
			why := cmp.Or(row.copyReason, row.readingReason, "read-failed")
			addFinding(report, opts, ReadinessFinding{
				Scope:     ReadinessScopeLibrary,
				Category:  CatFileUnreadable,
				Severity:  ReadinessSeverityError,
				ItemID:    it.id,
				Title:     title,
				Year:      it.year,
				VersionID: row.readingID,
				CopyID:    row.copyID,
				Location:  loc,
				Summary:   people.Printable(fmt.Sprintf("copy %s could not be read: %s", key, why)),
			})
			continue
		}
		if row.readingState != "read" || len(row.tracksRaw) == 0 {
			continue
		}
		if seenVersion[row.readingID] {
			continue
		}
		seenVersion[row.readingID] = true

		var reading media.Reading
		if err := json.Unmarshal(row.tracksRaw, &reading); err != nil {
			addFinding(report, opts, ReadinessFinding{
				Scope:     ReadinessScopeLibrary,
				Category:  CatFileUnreadable,
				Severity:  ReadinessSeverityError,
				ItemID:    it.id,
				Title:     title,
				Year:      it.year,
				VersionID: row.readingID,
				CopyID:    row.copyID,
				Location:  loc,
				Summary:   fmt.Sprintf("copy %s has unreadable stored metadata", key),
			})
			continue
		}

		hasEmbeddedImage := slices.ContainsFunc(reading.Tracks, func(t media.Track) bool {
			return t.Kind == "subtitle" && t.Image && !t.Beside && !t.Unreadable
		})
		if !row.subtitlesPrepared || (hasEmbeddedImage && !row.imagesPrepared) {
			report.Transient.PendingSubtitleBackfillCopies++
		}

		version := collection.VersionFromReading(row.readingID, row.trackListID, row.lengthMs, reading, "")
		videoEnd := int64(0)
		if row.videoEnd != nil {
			videoEnd = *row.videoEnd
		}
		copy := collection.Copy{
			ID:             row.copyID,
			VersionID:      row.readingID,
			TrackList:      row.trackListID,
			Location:       row.location,
			Key:            row.storeKey,
			Token:          row.token,
			Size:           row.size,
			Container:      row.container,
			StartMs:        row.startMs,
			PictureLate:    row.pictureLate,
			VideoEndTicks:  videoEnd,
			PictureStartMs: row.pictureStartMs,
			Reading:        reading,
			IndexWithdrawn: row.keyframeState == "none" && row.droppedKeyframes,
		}
		report.VersionsEvaluated++
		evaluateVersionReadiness(it, title, loc, version, copy, row, preparedMap, snap, opts, report)
	}
}

func evaluateVersionReadiness(
	it readinessItem,
	title, loc string,
	version collection.Version,
	copy collection.Copy,
	row readinessRow,
	preparedMap map[string]readinessPreparedState,
	snap transcode.ClusterSnapshot,
	opts ReadinessOptions,
	report *ReadinessReport,
) {
	picture := copy.Reading.Picture

	// Intrinsic container, picture, keyframe, and subtitle checks.
	if picture != nil && picture.DolbyVision != nil {
		dv := picture.DolbyVision
		if picture.HasNoBaseLayerDolbyVision() {
			addFinding(report, opts, ReadinessFinding{
				Scope:     ReadinessScopeLibrary,
				Category:  CatDVNoBaseLayer,
				Severity:  ReadinessSeverityWarn,
				ItemID:    it.id,
				Title:     title,
				Year:      it.year,
				VersionID: version.ID,
				CopyID:    copy.ID,
				Location:  loc,
				Summary:   fmt.Sprintf("Dolby Vision profile %d.%d has no base layer; cannot be tone-mapped for non-DV devices", dv.Profile, dv.Compatibility),
			})
		}
		if dv.Profile == 7 {
			switch dvEnhancementLayer(*picture) {
			case media.DolbyVisionFEL:
				addFinding(report, opts, ReadinessFinding{
					Scope:     ReadinessScopeLibrary,
					Category:  CatDVP7FEL,
					Severity:  ReadinessSeverityWarn,
					ItemID:    it.id,
					Title:     title,
					Year:      it.year,
					VersionID: version.ID,
					CopyID:    copy.ID,
					Location:  loc,
					Summary:   "Dolby Vision profile 7.6 FEL requires base-layer HDR10 fallback or re-encoding on non-native clients",
				})
			case media.DolbyVisionUnknown:
				addFinding(report, opts, ReadinessFinding{
					Scope:     ReadinessScopeLibrary,
					Category:  CatDVP7Unclassified,
					Severity:  ReadinessSeverityInfo,
					ItemID:    it.id,
					Title:     title,
					Year:      it.year,
					VersionID: version.ID,
					CopyID:    copy.ID,
					Location:  loc,
					Summary:   "Dolby Vision profile 7 enhancement layer is not yet classified as MEL or FEL",
				})
			}
		}
	}

	if picture != nil && spec.CopyCodec(picture.Codec) {
		switch {
		case copy.IndexWithdrawn:
			addFinding(report, opts, ReadinessFinding{
				Scope:     ReadinessScopeLibrary,
				Category:  CatKeyframeIndexWithdrawn,
				Severity:  ReadinessSeverityWarn,
				ItemID:    it.id,
				Title:     title,
				Year:      it.year,
				VersionID: version.ID,
				CopyID:    copy.ID,
				Location:  loc,
				Summary:   "keyframe index was withdrawn after a copy failure; HLS falls back to re-encoding",
			})
		case !row.hasFirstKeyframe || row.keyframeState == "none" || row.keyframeState == "over-limit" || !row.keyframesCuttable:
			detail := "no usable keyframe index; HLS falls back to re-encoding"
			switch {
			case row.keyframeState == "over-limit":
				detail = "keyframe index exceeded the reading limit; HLS falls back to re-encoding"
			case row.hasFirstKeyframe && row.keyframeState == "read" && !row.keyframesCuttable:
				detail = "keyframe gaps exceed the 12-second copy segment limit; HLS falls back to re-encoding"
			}
			addFinding(report, opts, ReadinessFinding{
				Scope:     ReadinessScopeLibrary,
				Category:  CatNoKeyframeIndex,
				Severity:  ReadinessSeverityWarn,
				ItemID:    it.id,
				Title:     title,
				Year:      it.year,
				VersionID: version.ID,
				CopyID:    copy.ID,
				Location:  loc,
				Summary:   detail,
			})
		}
	}

	if copy.Container == "mkv" && !row.imagesPrepared {
		cueless := 0
		for _, t := range copy.Reading.Tracks {
			if t.Kind != "subtitle" || !t.Image || t.Beside || t.Unreadable {
				continue
			}
			if !slices.Contains(row.cueTrackIDs, t.Index) {
				cueless++
			}
		}
		if cueless > 0 {
			addFinding(report, opts, ReadinessFinding{
				Scope:     ReadinessScopeLibrary,
				Category:  CatCuelessBitmapSubtitles,
				Severity:  ReadinessSeverityWarn,
				ItemID:    it.id,
				Title:     title,
				Year:      it.year,
				VersionID: version.ID,
				CopyID:    copy.ID,
				Location:  loc,
				Summary:   fmt.Sprintf("%d embedded bitmap subtitle track(s) have no cue index; mid-film seeks may miss active subtitles", cueless),
			})
		}
	}

	if (copy.Container == "mp4" || copy.Container == "mov") && (copy.StartMs > 0 || copy.PictureLate) {
		addFinding(report, opts, ReadinessFinding{
			Scope:     ReadinessScopeLibrary,
			Category:  CatMP4EmptyEditRepackage,
			Severity:  ReadinessSeverityInfo,
			ItemID:    it.id,
			Title:     title,
			Year:      it.year,
			VersionID: version.ID,
			CopyID:    copy.ID,
			Location:  loc,
			Summary:   "MP4/MOV empty edit offset forces HLS repackaging on players that misread edit lists",
		})
	}

	// Per-profile compatibility matrix and aggregated findings.
	hasKeyframes := row.hasFirstKeyframe && row.keyframeState == "read" && row.videoEnd != nil && *row.videoEnd > 0
	var losslessProfiles []string
	var losslessCodec string
	var tooSlowTonemapProfiles []string
	var tooSlowTonemapDetail string
	var tooSlowEncodeProfiles []string
	var tooSlowEncodeDetail string
	var memShortProfiles []string
	var memShortDetail string
	var scratchShortProfiles []string
	var scratchShortDetail string
	var preparedPendingProfiles []string

	lengthTicks, measured := readinessLengthTicks(copy, version)

	for i, profile := range opts.Profiles {
		summary := &report.Profiles[i]
		summary.TotalVersions++
		plan := planForReadiness(profile.Device, version, copy, hasKeyframes, row.keyframesCuttable)
		if len(plan.options) == 0 {
			summary.Unplayable++
			continue
		}
		top := plan.options[0]
		switch top.kind {
		case deliverFile:
			summary.DirectPlay++
			continue
		case deliverRemux:
			summary.Remux++
		case deliverAudio:
			summary.AudioConvert++
		case deliverLive:
			// Evaluated below for prepared coverage and idle-cluster admission.
		}

		// Lossless audio forced to convert on HLS fallback (lossless profiles only).
		if profile.Device.declaresLosslessAudio() {
			src := spec.Source{Streams: copy.Reading.Streams()}
			defaultIdx := src.DefaultAudio()
			if selected, _, hasSelected := selectedAudio(version, copy, trackPicks{}, defaultIdx); hasSelected {
				choice := profile.Device.soundToSend(version, copy, trackPicks{}, defaultIdx, 0)
				if profile.Device.playsAudio(selected) && !choice.copied && cannotCarryInStream(selected.Codec) {
					losslessProfiles = append(losslessProfiles, profile.Name)
					losslessCodec = people.Printable(selected.Codec)
				}
			}
		}

		if top.kind != deliverLive || picture == nil {
			continue
		}

		var liveOpts []deliveryOption
		for _, opt := range plan.options {
			if opt.kind == deliverLive {
				liveOpts = append(liveOpts, opt)
			}
		}
		if len(liveOpts) == 0 {
			continue
		}

		// Mirror Play's prepared-rendition check: the top option first, then equal-pixel-area HDR peers, and for a 4K
		// film every other option.
		topMade, err := buildReadinessSpec(profile.Device, version, copy, liveOpts[0].reencode, lengthTicks, measured)
		if err != nil {
			summary.LiveReencode++
			summary.LiveReencodeBlocked++
			continue
		}
		prepReady, prepPending := readinessPreparedStatus(profile.Device, version, copy, topMade, lengthTicks, measured, preparedMap, opts)
		topHDR, topArea := liveOpts[0].reencode.target.hdr(), liveOpts[0].reencode.width*liveOpts[0].reencode.height
		for _, other := range liveOpts[1:] {
			peer := topHDR && other.reencode.target.hdr() && other.reencode.width*other.reencode.height == topArea
			if prepReady || !peer && !picture.UltraHD() {
				break
			}
			made, err := buildReadinessSpec(profile.Device, version, copy, other.reencode, lengthTicks, measured)
			if err != nil {
				continue
			}
			prepReady, _ = readinessPreparedStatus(profile.Device, version, copy, made, lengthTicks, measured, preparedMap, opts)
		}
		if prepReady {
			summary.PreparedReady++
			continue
		}
		if prepPending {
			preparedPendingProfiles = append(preparedPendingProfiles, profile.Name)
		}

		summary.LiveReencode++
		if snap.LiveWorkerCount == 0 {
			summary.LiveReencodeBlocked++
			continue
		}

		// Walk Play's structural fallback chain before reporting a structural refusal.
		admitted := false
		sawUnconfirmed := false
		var firstRefusal transcode.Admission
		var firstMade spec.Spec
		for idx, opt := range liveOpts {
			made := topMade
			if idx > 0 {
				var buildErr error
				made, buildErr = buildReadinessSpec(profile.Device, version, copy, opt.reencode, lengthTicks, measured)
				if buildErr != nil {
					continue
				}
				if optReady, _ := readinessPreparedStatus(profile.Device, version, copy, made, lengthTicks, measured, preparedMap, opts); optReady {
					summary.LiveReencode--
					summary.PreparedReady++
					admitted = true
					break
				}
			}
			allowGPU := !made.HDRReencode() && !picture.Interlaced && made.ToneMap != spec.HLG
			adm, gpu := transcode.EvaluateEmptyClusterExplain(snap.Nodes, made, allowGPU)
			if adm.Reason == "" {
				if gpu.Encoder != "" {
					summary.LiveReencodeGPU++
				} else {
					summary.LiveReencodeCPU++
				}
				admitted = true
				break
			}
			if adm.UnconfirmedRehearsal {
				sawUnconfirmed = true
				continue
			}
			if firstRefusal.Reason == "" {
				firstRefusal = adm
				firstMade = made
			}
			if adm.Reason != spec.NoWorkerHoldsIt &&
				adm.Reason != spec.NoWorkerHasTheMemory &&
				adm.Reason != spec.NoWorkerHasTheScratch {
				break
			}
		}
		if admitted || sawUnconfirmed {
			continue
		}

		summary.LiveReencodeBlocked++
		switch firstRefusal.Reason {
		case spec.NoWorkerHasTheMemory:
			memShortProfiles = append(memShortProfiles, profile.Name)
			memShortDetail = firstRefusal.Text
		case spec.NoWorkerHasTheScratch:
			scratchShortProfiles = append(scratchShortProfiles, profile.Name)
			scratchShortDetail = firstRefusal.Text
		case spec.NoWorkerHoldsIt:
			if firstMade.ToneMap != "" {
				tooSlowTonemapProfiles = append(tooSlowTonemapProfiles, profile.Name)
				tooSlowTonemapDetail = firstRefusal.Text
			} else {
				tooSlowEncodeProfiles = append(tooSlowEncodeProfiles, profile.Name)
				tooSlowEncodeDetail = firstRefusal.Text
			}
		}
	}

	if len(losslessProfiles) > 0 {
		addFinding(report, opts, ReadinessFinding{
			Scope:     ReadinessScopeLibrary,
			Category:  CatLosslessForcedConvert,
			Severity:  ReadinessSeverityWarn,
			ItemID:    it.id,
			Title:     title,
			Year:      it.year,
			VersionID: version.ID,
			CopyID:    copy.ID,
			Location:  loc,
			Profiles:  losslessProfiles,
			Summary:   fmt.Sprintf("HLS fallback forces conversion of %s audio (%s)", losslessCodec, streamCannotCarrySound),
		})
	}
	if len(tooSlowTonemapProfiles) > 0 {
		addFinding(report, opts, ReadinessFinding{
			Scope:     ReadinessScopeCluster,
			Category:  CatClusterTooSlowTonemap,
			Severity:  ReadinessSeverityError,
			ItemID:    it.id,
			Title:     title,
			Year:      it.year,
			VersionID: version.ID,
			CopyID:    copy.ID,
			Location:  loc,
			Profiles:  tooSlowTonemapProfiles,
			Summary:   people.Printable(tooSlowTonemapDetail),
		})
	}
	if len(tooSlowEncodeProfiles) > 0 {
		addFinding(report, opts, ReadinessFinding{
			Scope:     ReadinessScopeCluster,
			Category:  CatClusterTooSlowEncode,
			Severity:  ReadinessSeverityError,
			ItemID:    it.id,
			Title:     title,
			Year:      it.year,
			VersionID: version.ID,
			CopyID:    copy.ID,
			Location:  loc,
			Profiles:  tooSlowEncodeProfiles,
			Summary:   people.Printable(tooSlowEncodeDetail),
		})
	}
	if len(memShortProfiles) > 0 {
		addFinding(report, opts, ReadinessFinding{
			Scope:     ReadinessScopeCluster,
			Category:  CatClusterMemoryShort,
			Severity:  ReadinessSeverityError,
			ItemID:    it.id,
			Title:     title,
			Year:      it.year,
			VersionID: version.ID,
			CopyID:    copy.ID,
			Location:  loc,
			Profiles:  memShortProfiles,
			Summary:   people.Printable(memShortDetail),
		})
	}
	if len(scratchShortProfiles) > 0 {
		addFinding(report, opts, ReadinessFinding{
			Scope:     ReadinessScopeCluster,
			Category:  CatClusterScratchShort,
			Severity:  ReadinessSeverityError,
			ItemID:    it.id,
			Title:     title,
			Year:      it.year,
			VersionID: version.ID,
			CopyID:    copy.ID,
			Location:  loc,
			Profiles:  scratchShortProfiles,
			Summary:   people.Printable(scratchShortDetail),
		})
	}
	if len(preparedPendingProfiles) > 0 {
		addFinding(report, opts, ReadinessFinding{
			Scope:     ReadinessScopeCluster,
			Category:  CatPreparedPending,
			Severity:  ReadinessSeverityInfo,
			ItemID:    it.id,
			Title:     title,
			Year:      it.year,
			VersionID: version.ID,
			CopyID:    copy.ID,
			Location:  loc,
			Profiles:  preparedPendingProfiles,
			Summary:   "prepared rendition for this configured location is not ready yet",
		})
	}
}

func readinessLengthTicks(copy collection.Copy, version collection.Version) (lengthTicks int64, measured bool) {
	if copy.VideoEndTicks > 0 && copy.VideoEndTicks > copy.PictureStartMs*ticksPerMs {
		return copy.VideoEndTicks - copy.PictureStartMs*ticksPerMs, true
	}
	picture := copy.Reading.Picture
	switch {
	case picture != nil && picture.LengthMs > 0:
		return picture.LengthMs * ticksPerMs, false
	case version.LengthMs != nil && *version.LengthMs > 0:
		return *version.LengthMs * ticksPerMs, false
	}
	return 0, false
}

// planForReadiness mirrors planVersion without transferring keyframe arrays.
func planForReadiness(device Device, version collection.Version, found collection.Copy, hasKeyframes, keyframesCuttable bool) versionPlan {
	plan := versionPlan{unknown: []string{unknownPicks, unknownCap}}
	picture := found.Reading.Picture
	reject := func(kind deliveryKind, target reencodeTarget, why string) {
		plan.rejected = append(plan.rejected, deliveryRejection{kind: kind, target: target, why: why})
	}

	if shown, why := device.fileFor(version, found, trackPicks{}); why != "" {
		reject(deliverFile, reencodeTarget{}, why)
	} else {
		plan.options = append(plan.options, deliveryOption{kind: deliverFile, shown: shown, width: picture.Width, height: picture.Height})
	}

	if cut, why := copySourceForReadiness(device, version, found, hasKeyframes, keyframesCuttable); why != "" {
		reject(deliverRemux, reencodeTarget{}, why)
	} else {
		plan.options = append(plan.options, deliveryOption{kind: cut.soundKind(device, version, found), shown: cut.shown, width: picture.Width, height: picture.Height})
	}

	if why := device.reencodeFact(version, found); why != "" {
		reject(deliverLive, reencodeTarget{}, why)
	} else {
		chain := automaticReencodeOptions(device, *picture, 0, reencodeFailures{})
		for _, each := range chain {
			plan.options = append(plan.options, deliveryOption{kind: deliverLive, shown: each.target.shown,
				width: each.width, height: each.height, reencode: each})
		}
	}
	plan.ranked = rankedBecause(plan.options)
	return plan
}

func copySourceForReadiness(device Device, version collection.Version, found collection.Copy, hasKeyframes, keyframesCuttable bool) (*copySource, string) {
	shown, why := device.copyGate(version, found)
	if why != "" {
		return nil, why
	}
	source := spec.Source{ID: compact(found.ID), ETag: found.Token, Container: found.Container, Size: found.Size,
		RunTimeTicks: lengthOf(version) * ticksPerMs, Streams: found.Reading.Streams(), VideoEnd: found.VideoEndTicks}
	switch {
	case !source.CanCopyPicture():
		return nil, "picture-not-copyable"
	case !hasKeyframes:
		return nil, "no-keyframe-index"
	case !keyframesCuttable:
		return nil, "keyframes-not-cuttable"
	}
	return &copySource{source: source, end: found.VideoEndTicks, picture: *found.Reading.Picture, shown: shown}, ""
}

func buildReadinessSpec(device Device, version collection.Version, found collection.Copy, opt reencodeOption, lengthTicks int64, measured bool) (spec.Spec, error) {
	picture := found.Reading.Picture
	width, height, level, ok := device.reencodeFrameFor(*picture, opt.boxWidth, opt.boxHeight, opt.target.codec, opt.target.shown)
	if !ok {
		return spec.Spec{}, errors.New("no frame fits device")
	}
	source := spec.Source{ID: compact(found.ID), ETag: found.Token, Container: found.Container, Size: found.Size,
		RunTimeTicks: lengthOf(version) * ticksPerMs, Streams: found.Reading.Streams()}
	choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
	params := spec.Params{SourceID: compact(found.ID), AudioIndex: choice.index, Copy: false,
		VideoBitrate: spec.Unlimited - convertedAudioBitrate, AudioBitrate: convertedAudioBitrate}
	if choice.copied {
		params.AudioCodecs, params.MaxAudioChannels = []string{choice.track.Codec}, choice.track.Channels
	}
	made, err := spec.NewSpec(compact(version.ID), params, source)
	if err != nil {
		return spec.Spec{}, err
	}
	if opt.target.hdr() {
		made = made.FramedHDR(width, height, level, picture.Codec, opt.target.codec, opt.target.transfer)
	} else {
		made = made.Framed(width, height, level, picture.Codec)
	}
	made.LengthMs = lengthTicks / ticksPerMs
	made.Estimated = !measured
	return made, nil
}

func readinessPreparedStatus(
	device Device,
	version collection.Version,
	found collection.Copy,
	made spec.Spec,
	lengthTicks int64,
	measured bool,
	preparedMap map[string]readinessPreparedState,
	opts ReadinessOptions,
) (ready, pending bool) {
	isHDR := made.HDRReencode()
	selectedTrack, selectedIndex, hasSelected := selectedAudio(version, found, trackPicks{}, -1)
	silent := (spec.Source{Streams: found.Reading.Streams()}).DefaultAudio() < 0

	// Check separate video-only 1080p SDR prepared rendition when eligible.
	if !isHDR && silent && !hasSelected && selectedIndex < 0 {
		if videoRend, ok := transcode.PreparedVideoSpec(version.ID, found, lengthTicks, measured); ok && preparedVideoMatches(made, videoRend) {
			if st, exists := preparedMap[videoRend.Hash()]; exists && st.ready {
				return true, false
			}
			if slices.Contains(opts.Prepare, found.Location) {
				pending = true
			}
		}
	} else if !isHDR && device.SeparateAudio() && hasSelected {
		if videoRend, ok := transcode.PreparedVideoSpec(version.ID, found, lengthTicks, measured); ok {
			if _, soundOK := separatePreparedEligible(device, version, found, trackPicks{}, 0); soundOK && preparedVideoMatches(made, videoRend) {
				if st, exists := preparedMap[videoRend.Hash()]; exists && st.ready {
					return true, false
				}
				if slices.Contains(opts.Prepare, found.Location) {
					pending = true
				}
			}
		}
	}

	// Check combined prepared rendition.
	var rendition spec.Spec
	var ok bool
	switch {
	case isHDR && selectedIndex >= 0:
		rendition, ok = transcode.PreparedHDRSpecForAudio(version.ID, found, lengthTicks, measured, selectedIndex, made.VideoCodec)
		if ok && rendition.AudioIndex != selectedIndex {
			ok = false
		}
	case isHDR:
		rendition, ok = transcode.PreparedHDRSpec(version.ID, found, lengthTicks, measured, made.VideoCodec)
	case selectedIndex >= 0:
		rendition, ok = transcode.PreparedSpecForAudio(version.ID, found, lengthTicks, measured, selectedIndex)
		if ok && rendition.AudioIndex != selectedIndex {
			ok = false
		}
	default:
		rendition, ok = transcode.PreparedSpec(version.ID, found, lengthTicks, measured)
	}
	if ok && rendition.AudioIndex >= 0 {
		if !device.playsOverHLS(collection.Track{Codec: "aac", Channels: convertedAudioChannels}) {
			ok = false
		} else if hasSelected && rendition.AudioCopy != "" && device.cannot(version.ID, selectedTrack.ID) {
			ok = false
		}
	}
	if ok && preparedCombinedMatches(made, rendition) {
		if st, exists := preparedMap[rendition.Hash()]; exists && st.ready {
			return true, false
		}
		if (isHDR && slices.Contains(opts.PrepareHDR, found.Location)) ||
			(!isHDR && slices.Contains(opts.Prepare, found.Location)) {
			pending = true
		}
	}
	return false, pending
}

func addFinding(report *ReadinessReport, opts ReadinessOptions, f ReadinessFinding) {
	if opts.Scope != ReadinessScopeAll && f.Scope != opts.Scope {
		return
	}
	if opts.MinSeverity != "" && severityRank(f.Severity) < severityRank(opts.MinSeverity) {
		return
	}
	if len(opts.Categories) > 0 && !slices.Contains(opts.Categories, f.Category) {
		return
	}
	report.Findings = append(report.Findings, f)
}

func severityRank(s string) int {
	switch s {
	case ReadinessSeverityError:
		return 3
	case ReadinessSeverityWarn:
		return 2
	case ReadinessSeverityInfo:
		return 1
	default:
		return 0
	}
}
