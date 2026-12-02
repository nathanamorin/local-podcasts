package podcast

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nathanamorin/local-podcasts/metrics"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"k8s.io/klog/v2"
)

// JobType identifies the kind of background work a Job represents. Jobs are
// produced by the main app (which owns the SQLite DB) and consumed by
// separate, horizontally-scalable worker pods over the internal
// claim/complete HTTP API (see handlers/jobs.go) — workers never touch the
// DB directly.
type JobType string

const (
	JobTypeDownload    JobType = "download"
	JobTypeFingerprint JobType = "fingerprint"
	// JobTypeDetectAds is never claimed by the external worker-pod API
	// (see handlers.ClaimJob's accepted types) - it requires direct,
	// indexed DB access to compare fingerprints, so it's claimed and run
	// in-process by the main app itself (see detectAdsLoop in cmd/server).
	JobTypeDetectAds JobType = "detect_ads"
	// JobTypeTranscribe is a whisper (kronk/bucky) transcription of an
	// already-downloaded episode's audio, claimed by the same CPU worker
	// fleet as JobTypeFingerprint.
	JobTypeTranscribe JobType = "transcribe"
)

// Job priorities: higher is claimed first (ClaimJob orders by priority DESC,
// then created_at). Downloads come first so new episodes become playable
// ASAP; fingerprinting (ad detection) and transcription are nice-to-have
// enrichment that can lag behind, so they only run once there are no
// pending downloads for a worker to pick up.
const (
	JobPriorityLow     = 0
	JobPriorityDefault = 50
	JobPriorityHigh    = 100
)

// jobPriorityFor returns the claim priority for a job type.
func jobPriorityFor(t JobType) int {
	switch t {
	case JobTypeDownload:
		return JobPriorityHigh
	case JobTypeFingerprint, JobTypeTranscribe:
		return JobPriorityLow
	default:
		return JobPriorityDefault
	}
}

// JobStatus is the lifecycle state of a Job.
type JobStatus string

const (
	JobStatusPending    JobStatus = "pending"
	JobStatusProcessing JobStatus = "processing"
	JobStatusDone       JobStatus = "done"
	JobStatusFailed     JobStatus = "failed"
)

// jobLeaseTimeout bounds how long a worker may hold a claimed job before it's
// considered abandoned (e.g. the worker pod crashed or was evicted) and
// requeued for another worker to pick up.
const jobLeaseTimeout = 30 * time.Minute

// transcribeJobLeaseTimeout is a longer lease for JobTypeTranscribe:
// whisper inference on CPU (the "base" model) can take substantially
// longer than jobLeaseTimeout for a long episode, and requeuing a job
// that's still being legitimately worked on just duplicates the (slow) work
// across two workers.
const transcribeJobLeaseTimeout = 3 * time.Hour

// jobMaxAttempts bounds retries before a job is marked failed instead of
// requeued, so a permanently-broken episode doesn't retry forever.
const jobMaxAttempts = 5

// Job is a unit of background work (download an episode's audio, or compute
// fingerprints for an already-downloaded episode) claimed and completed by
// worker pods via the internal HTTP API.
type Job struct {
	ID   string  `json:"id" gorm:"primaryKey"`
	Type JobType `json:"type" gorm:"index"`
	// status,priority,episode_published_at is a composite index backing
	// ClaimJob's "WHERE status = pending ORDER BY priority DESC,
	// episode_published_at DESC LIMIT 1" query (it also serves
	// PendingJobCount's status-only filter as a prefix; it replaced the
	// older status,priority,created_at index, which InitDB drops). Without
	// it, that ORDER BY requires sorting every matching row from scratch on
	// every single claim call - with a backlog of tens of thousands of
	// pending jobs and dozens of worker pods polling every few seconds on a
	// single serialized writer connection, that made claims queue up
	// severely enough that almost no jobs got processed.
	PodcastID string    `json:"podcast_id" gorm:"index"`
	EpisodeID string    `json:"episode_id" gorm:"index"`
	Status    JobStatus `json:"status" gorm:"index:idx_job_status_priority_published,priority:1"`
	// Priority is derived from Type at enqueue time (see jobPriorityFor);
	// higher is claimed first.
	Priority int `json:"priority" gorm:"not null;default:0;index:idx_job_status_priority_published,priority:2,sort:desc"`
	// EpisodePublishedAt is copied from the episode's PublishTimestamp at
	// enqueue time (denormalized rather than joined at claim time, so
	// ClaimJob's hot-path query can still be served entirely by the
	// status,priority,episode_published_at index - see ClaimJob). Within a
	// priority tier, jobs for newer episodes are claimed first, on the
	// theory that a newly-released episode is more likely to be waiting on
	// a listener than a months-old backlog episode being processed FIFO.
	//
	// NOT NULL matters: PostgreSQL sorts NULLs *first* under DESC, so a
	// nullable column let every job with a NULL here (rows that predate the
	// column) jump ahead of all correctly-dated jobs, in arbitrary order.
	// InitDB converts legacy NULLs to 0 before AutoMigrate applies this
	// constraint, and BackfillJobEpisodePublishedAt then fills in the real
	// value from the episode.
	EpisodePublishedAt int64      `json:"episode_published_at" gorm:"not null;default:0;index:idx_job_status_priority_published,priority:3,sort:desc"`
	Attempts           int        `json:"attempts"`
	ClaimedBy          string     `json:"claimed_by,omitempty"`
	ClaimedAt          *time.Time `json:"claimed_at,omitempty"`
	Error              string     `json:"error,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
}

// HashBits is a 64-bit audio-fingerprint hash (see the fingerprint package).
// It's stored as its bit-for-bit reinterpreted int64, because database/sql
// drivers (including SQLite) only accept int64 driver.Values - a uint64 with
// the high bit set (true for ~half of all hash values) fails with
// "uint64 values with high bit set are not supported". Use Uint64() to get
// the value back out for bitwise comparisons (Hamming distance, bucketing).
type HashBits uint64

func (h HashBits) Value() (driver.Value, error) {
	return int64(h), nil
}

func (h *HashBits) Scan(src interface{}) error {
	i, ok := src.(int64)
	if !ok {
		return fmt.Errorf("HashBits.Scan: unsupported source type %T", src)
	}
	*h = HashBits(i)
	return nil
}

// Uint64 returns the hash's bit pattern as an unsigned integer, for use in
// bitwise comparisons (the DB-storage representation is intentionally a
// bit-reinterpreted int64 - see HashBits).
func (h HashBits) Uint64() uint64 {
	return uint64(h)
}

// hashBucketShift matches FindAdCandidates'/detectAdsForEpisode's bucketing:
// the top 24 bits of the 64-bit hash. Precomputing and storing this at
// insert time (rather than computing it in every comparison query) lets the
// per-episode ad-detection job use an indexed, bucket-scoped lookup instead
// of pulling the entire (tens-of-millions-of-rows-and-growing)
// episode_fingerprints table into memory.
const hashBucketShift = 40

// hashBucket computes the bucket key for a hash, as an unsigned (logical,
// non-sign-extending) right shift - matching Go's uint64 >> semantics
// exactly regardless of the hash's sign bit.
func hashBucket(h uint64) uint32 {
	return uint32(h >> hashBucketShift)
}

// EpisodeFingerprint is one overlapping-window audio fingerprint (see the
// fingerprint package for how the hash is computed) for a given episode,
// used to detect segments (e.g. ads) shared across episodes.
// Every query filters on PodcastID/EpisodeID or PodcastID/HashBucket
// together (applyFingerprintResult's delete-then-insert, detectAdsForEpisode
// in ads.go), so those two composite indexes are the only secondary indexes.
// Deliberately no single-column indexes: on this table's scale (tens of
// millions of rows) they went unused while every insert still paid to
// maintain them - especially hash/hash_bucket, whose effectively random
// keys turn each inserted row into a random page write across a multi-GB
// index. InitDB drops the ones older schemas created (see
// droppedFingerprintIndexes).
type EpisodeFingerprint struct {
	ID         uint     `json:"-" gorm:"primaryKey;autoIncrement"`
	PodcastID  string   `json:"podcast_id" gorm:"index:idx_episode_fingerprints_podcast_episode,priority:1;index:idx_episode_fingerprints_podcast_hash_bucket,priority:1"`
	EpisodeID  string   `json:"episode_id" gorm:"index:idx_episode_fingerprints_podcast_episode,priority:2"`
	StartSec   float64  `json:"start_sec"`
	Hash       HashBits `json:"hash"`
	HashBucket uint32   `json:"-" gorm:"index:idx_episode_fingerprints_podcast_hash_bucket,priority:2"`
}

// enqueueJob creates a pending job for the given episode, unless one of the
// same type already exists for it in a non-terminal state (pending or
// processing) — keeps re-syncing a feed or re-running backfill idempotent.
// Returns whether a new job was actually created.
func enqueueJob(db *gorm.DB, jobType JobType, podcastID, episodeID string, episodePublishedAt int64) (bool, error) {
	var existing int64
	err := db.Model(&Job{}).
		Where("type = ? AND podcast_id = ? AND episode_id = ? AND status IN ?",
			jobType, podcastID, episodeID, []JobStatus{JobStatusPending, JobStatusProcessing}).
		Count(&existing).Error
	if err != nil {
		return false, fmt.Errorf("check existing jobs: %w", err)
	}
	if existing > 0 {
		return false, nil
	}

	job := Job{
		ID:                 uuid.NewString(),
		Type:               jobType,
		Priority:           jobPriorityFor(jobType),
		PodcastID:          podcastID,
		EpisodeID:          episodeID,
		EpisodePublishedAt: episodePublishedAt,
		Status:             JobStatusPending,
	}
	if err := db.Create(&job).Error; err != nil {
		return false, err
	}
	return true, nil
}

// EnqueueDownloadJob enqueues a job for a worker to download an episode's
// audio file.
func EnqueueDownloadJob(db *gorm.DB, podcastID, episodeID string, episodePublishedAt int64) error {
	_, err := enqueueJob(db, JobTypeDownload, podcastID, episodeID, episodePublishedAt)
	return err
}

// EnqueueFingerprintJob enqueues a job for a worker to compute audio
// fingerprints for an already-downloaded episode.
func EnqueueFingerprintJob(db *gorm.DB, podcastID, episodeID string, episodePublishedAt int64) error {
	_, err := enqueueJob(db, JobTypeFingerprint, podcastID, episodeID, episodePublishedAt)
	return err
}

// EnqueueTranscribeJob enqueues a job for a worker to transcribe an
// already-downloaded episode's audio with whisper.
func EnqueueTranscribeJob(db *gorm.DB, podcastID, episodeID string, episodePublishedAt int64) error {
	_, err := enqueueJob(db, JobTypeTranscribe, podcastID, episodeID, episodePublishedAt)
	return err
}

// EnqueueMissingTranscribeJobs scans for episodes that have a downloaded
// audio file but no transcript yet (e.g. episodes downloaded before
// transcription existed, or whose transcribe job previously failed), and
// enqueues a transcribe job for each. Returns the number of jobs actually
// enqueued. See EnqueueMissingFingerprintJobs's doc comment for why this is
// two cheap indexed queries plus an in-memory set diff rather than a single
// correlated-subquery NOT IN.
func EnqueueMissingTranscribeJobs(db *gorm.DB) (int, error) {
	var episodes []Episode
	if err := db.Model(&Episode{}).Where("audio_file != ?", "").Find(&episodes).Error; err != nil {
		return 0, fmt.Errorf("list downloaded episodes: %w", err)
	}

	var transcribedIDs []string
	if err := db.Model(&EpisodeTranscript{}).Pluck("episode_id", &transcribedIDs).Error; err != nil {
		return 0, fmt.Errorf("list episodes with transcripts: %w", err)
	}
	transcribed := make(map[string]struct{}, len(transcribedIDs))
	for _, id := range transcribedIDs {
		transcribed[id] = struct{}{}
	}

	enqueued := 0
	for _, ep := range episodes {
		if _, ok := transcribed[ep.Id]; ok {
			continue
		}
		created, err := enqueueJob(db, JobTypeTranscribe, ep.PodcastID, ep.Id, ep.PublishTimestamp)
		if err != nil {
			return enqueued, fmt.Errorf("enqueue transcribe job for episode %s: %w", ep.Id, err)
		}
		if created {
			enqueued++
		}
	}
	return enqueued, nil
}

// EnqueueMissingFingerprintJobs scans for episodes that have a downloaded
// audio file but no fingerprint data (e.g. episodes downloaded before
// fingerprinting existed, or whose fingerprint job previously failed - note
// enqueueJob only skips episodes with an in-flight pending/processing job,
// so this safely retries ones stuck in a failed state too), and enqueues a
// fingerprint job for each. Returns the number of jobs actually enqueued.
//
// Deliberately avoids a single "id NOT IN (SELECT episode_id FROM
// episode_fingerprints)" query: SQLite planned that as a per-episode
// correlated scan of the (large, chunk-per-5s-window) fingerprints table,
// which - combined with the app's small shared connection pool (see
// podcast/db.go) - tied up every available connection and stalled other DB
// access for the entire app for several minutes. Two cheap indexed queries
// plus an in-memory set diff avoids that.
func EnqueueMissingFingerprintJobs(db *gorm.DB) (int, error) {
	var episodes []Episode
	if err := db.Model(&Episode{}).Where("audio_file != ?", "").Find(&episodes).Error; err != nil {
		return 0, fmt.Errorf("list downloaded episodes: %w", err)
	}

	var fingerprintedIDs []string
	if err := db.Model(&EpisodeFingerprint{}).Distinct("episode_id").Pluck("episode_id", &fingerprintedIDs).Error; err != nil {
		return 0, fmt.Errorf("list episodes with fingerprints: %w", err)
	}
	fingerprinted := make(map[string]struct{}, len(fingerprintedIDs))
	for _, id := range fingerprintedIDs {
		fingerprinted[id] = struct{}{}
	}

	enqueued := 0
	for _, ep := range episodes {
		if _, ok := fingerprinted[ep.Id]; ok {
			continue
		}
		created, err := enqueueJob(db, JobTypeFingerprint, ep.PodcastID, ep.Id, ep.PublishTimestamp)
		if err != nil {
			return enqueued, fmt.Errorf("enqueue fingerprint job for episode %s: %w", ep.Id, err)
		}
		if created {
			enqueued++
		}
	}
	return enqueued, nil
}

// GetJob looks up a job by ID.
func GetJob(db *gorm.DB, jobID string) (*Job, error) {
	var job Job
	if err := db.First(&job, "id = ?", jobID).Error; err != nil {
		return nil, err
	}
	return &job, nil
}

// requeueStuckJobsInterval bounds how often ClaimJob actually runs the
// requeue-stuck-jobs scan. jobLeaseTimeout is 30 minutes, so there's no need
// for sub-second precision; running it on every single claim call needlessly
// adds an extra write-transaction (competing with every other
// claim/complete across potentially dozens of worker pods) on top of the
// claim itself, which under a large backlog measurably starved real claim
// throughput.
const requeueStuckJobsInterval = 30 * time.Second

var (
	requeueStuckJobsMu      sync.Mutex
	requeueStuckJobsLastRun time.Time
)

// requeueStuckJobs resets any job that's been claimed longer than
// jobLeaseTimeout back to pending, so a crashed/evicted worker doesn't strand
// its job forever. Throttled to at most once per requeueStuckJobsInterval
// (see its doc comment) regardless of how often it's called.
func requeueStuckJobs(db *gorm.DB) error {
	requeueStuckJobsMu.Lock()
	if time.Since(requeueStuckJobsLastRun) < requeueStuckJobsInterval {
		requeueStuckJobsMu.Unlock()
		return nil
	}
	requeueStuckJobsLastRun = time.Now()
	requeueStuckJobsMu.Unlock()

	// Two queries (rather than one) because JobTypeTranscribe uses a
	// longer lease (see jobLeaseTimeoutFor) - a single cutoff would either
	// requeue in-flight transcriptions too eagerly or let stuck
	// download/fingerprint jobs linger for hours.
	cutoff := time.Now().Add(-jobLeaseTimeout)
	if err := db.Model(&Job{}).
		Where("status = ? AND claimed_at < ? AND type != ?", JobStatusProcessing, cutoff, JobTypeTranscribe).
		Updates(map[string]interface{}{"status": JobStatusPending, "claimed_by": "", "claimed_at": nil}).Error; err != nil {
		return err
	}

	transcribeCutoff := time.Now().Add(-transcribeJobLeaseTimeout)
	return db.Model(&Job{}).
		Where("status = ? AND claimed_at < ? AND type = ?", JobStatusProcessing, transcribeCutoff, JobTypeTranscribe).
		Updates(map[string]interface{}{"status": JobStatusPending, "claimed_by": "", "claimed_at": nil}).Error
}

// BackfillJobPriorities sets Priority on existing non-terminal jobs whose
// stored priority doesn't match jobPriorityFor(type) - e.g. jobs enqueued
// before the priority column existed (which AutoMigrate defaults to 0), or
// after the priority mapping changes. Cheap and idempotent: run at startup.
func BackfillJobPriorities(db *gorm.DB) error {
	for _, t := range []JobType{JobTypeDownload, JobTypeFingerprint, JobTypeDetectAds, JobTypeTranscribe} {
		p := jobPriorityFor(t)
		res := db.Model(&Job{}).
			Where("type = ? AND priority != ? AND status IN ?", t, p, []JobStatus{JobStatusPending, JobStatusProcessing}).
			Update("priority", p)
		if res.Error != nil {
			return fmt.Errorf("backfill priority for %s jobs: %w", t, res.Error)
		}
		if res.RowsAffected > 0 {
			klog.Infof("backfilled priority=%d on %d %s jobs", p, res.RowsAffected, t)
		}
	}
	return nil
}

// BackfillJobEpisodePublishedAt sets EpisodePublishedAt on existing
// non-terminal jobs that predate the column (left 0 - legacy NULLs are
// converted to 0 by InitDB first), by copying it from the referenced
// episode's PublishTimestamp. Jobs
// stuck at 0 would otherwise sort last under ClaimJob's "newest episode
// first" ordering, starving them behind every correctly-populated job.
// Cheap and idempotent: run at startup.
func BackfillJobEpisodePublishedAt(db *gorm.DB) error {
	res := db.Exec(`
		UPDATE jobs
		SET episode_published_at = episodes.publish_timestamp
		FROM episodes
		WHERE jobs.episode_id = episodes.id
		  AND jobs.podcast_id = episodes.podcast_id
		  AND jobs.episode_published_at = 0
		  AND episodes.publish_timestamp != 0
		  AND jobs.status IN ?`, []JobStatus{JobStatusPending, JobStatusProcessing})
	if res.Error != nil {
		return fmt.Errorf("backfill episode_published_at: %w", res.Error)
	}
	if res.RowsAffected > 0 {
		klog.Infof("backfilled episode_published_at on %d jobs", res.RowsAffected)
	}
	return nil
}

// ClaimJob atomically claims the highest-priority (then newest-episode)
// pending job matching one of the given types, for the named worker. It
// returns (nil, nil) if no job is available.
func ClaimJob(db *gorm.DB, types []JobType, workerID string) (*Job, error) {
	if err := requeueStuckJobs(db); err != nil {
		klog.Errorf("error requeuing stuck jobs: %s", err)
	}

	var claimed *Job
	err := db.Transaction(func(tx *gorm.DB) error {
		// Unlike SQLite (where a single physical writer made a plain read-
		// then-write safe by construction), PostgreSQL allows truly
		// concurrent transactions, so a plain SELECT here could let two
		// worker claims race to read the same pending job before either
		// commits its update (a lost-update/double-claim bug). FOR UPDATE
		// SKIP LOCKED makes the claim atomic: it row-locks the selected
		// job for this transaction and instructs other concurrent claims
		// to skip rows already locked by an in-flight claim instead of
		// blocking on them, so many worker pods can claim different
		// pending jobs in parallel without ever double-claiming one.
		var job Job
		err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("type IN ? AND status = ?", types, JobStatusPending).
			Order("priority DESC, episode_published_at DESC").
			// Take, not First: First appends ", id" to the ORDER BY,
			// which the status,priority,episode_published_at index can't
			// satisfy.
			Take(&job).Error
		if err != nil {
			if err == gorm.ErrRecordNotFound {
				return nil
			}
			return err
		}

		now := time.Now()
		job.Status = JobStatusProcessing
		job.ClaimedBy = workerID
		job.ClaimedAt = &now
		job.Attempts++
		if err := tx.Save(&job).Error; err != nil {
			return err
		}
		claimed = &job
		return nil
	})
	return claimed, err
}

// DownloadJobResult is the payload a worker POSTs back on a successful
// download job.
type DownloadJobResult struct {
	LocalFilename string `json:"local_filename"`
	LengthSeconds int64  `json:"length_seconds"`
}

// FingerprintJobResult is the payload a worker POSTs back on a successful
// fingerprint job.
type FingerprintJobResult struct {
	Chunks []FingerprintChunk `json:"chunks"`
}

// FingerprintChunk is a single hashed window within an episode.
type FingerprintChunk struct {
	StartSec float64 `json:"start_sec"`
	Hash     uint64  `json:"hash"`
}

// TranscribeJobResult is the payload a worker POSTs back on a successful
// transcribe job.
type TranscribeJobResult struct {
	Language string              `json:"language"`
	Text     string              `json:"text"`
	Segments []TranscriptSegment `json:"segments"`
}

// CompleteJob records the outcome of a claimed job. On failure it requeues
// the job (up to jobMaxAttempts) or marks it failed. On success it applies
// the type-specific result (updating the Episode row for downloads, or
// writing EpisodeFingerprint rows for fingerprinting) and, for downloads,
// chains a fingerprint job for the same episode.
func CompleteJob(db *gorm.DB, jobID string, success bool, errMsg string, result json.RawMessage) error {
	var job Job
	if err := db.First(&job, "id = ?", jobID).Error; err != nil {
		return fmt.Errorf("job %s not found: %w", jobID, err)
	}

	if !success {
		job.Error = errMsg
		if job.Attempts >= jobMaxAttempts {
			job.Status = JobStatusFailed
			klog.Errorf("job %s (%s, episode %s) failed permanently after %d attempts: %s",
				job.ID, job.Type, job.EpisodeID, job.Attempts, errMsg)
		} else {
			job.Status = JobStatusPending
			job.ClaimedBy = ""
			job.ClaimedAt = nil
		}
		return db.Save(&job).Error
	}

	switch job.Type {
	case JobTypeDownload:
		if err := applyDownloadResult(db, &job, result); err != nil {
			return err
		}
	case JobTypeFingerprint:
		if err := applyFingerprintResult(db, &job, result); err != nil {
			return err
		}
	case JobTypeTranscribe:
		if err := applyTranscribeResult(db, &job, result); err != nil {
			return err
		}
	case JobTypeDetectAds:
		// No result payload to apply - detectAdsForEpisode (run by the
		// in-process loop that claims these jobs) writes AdSegment rows
		// itself before calling CompleteJob.
	default:
		return fmt.Errorf("unknown job type %q", job.Type)
	}

	job.Status = JobStatusDone
	job.Error = ""
	if err := db.Save(&job).Error; err != nil {
		return err
	}

	switch job.Type {
	case JobTypeDownload:
		if err := EnqueueFingerprintJob(db, job.PodcastID, job.EpisodeID, job.EpisodePublishedAt); err != nil {
			klog.Errorf("error enqueuing fingerprint job for episode %s: %s", job.EpisodeID, err)
		}
		// Transcription only depends on the downloaded audio (same as
		// fingerprinting), not on fingerprinting itself, so it's enqueued
		// in parallel rather than chained after the fingerprint job.
		if err := EnqueueTranscribeJob(db, job.PodcastID, job.EpisodeID, job.EpisodePublishedAt); err != nil {
			klog.Errorf("error enqueuing transcribe job for episode %s: %s", job.EpisodeID, err)
		}
	case JobTypeFingerprint:
		if _, err := enqueueJob(db, JobTypeDetectAds, job.PodcastID, job.EpisodeID, job.EpisodePublishedAt); err != nil {
			klog.Errorf("error enqueuing ad-detection job for episode %s: %s", job.EpisodeID, err)
		}
	}
	return nil
}

func applyDownloadResult(db *gorm.DB, job *Job, result json.RawMessage) error {
	var r DownloadJobResult
	if err := json.Unmarshal(result, &r); err != nil {
		return fmt.Errorf("parse download result: %w", err)
	}
	if r.LocalFilename == "" {
		return fmt.Errorf("download result missing local_filename")
	}

	var ep Episode
	if err := db.Where("podcast_id = ? AND id = ?", job.PodcastID, job.EpisodeID).First(&ep).Error; err != nil {
		return fmt.Errorf("load episode %s: %w", job.EpisodeID, err)
	}
	ep.AudioFile = r.LocalFilename
	ep.Length = r.LengthSeconds
	if err := db.Save(&ep).Error; err != nil {
		return fmt.Errorf("save episode %s: %w", job.EpisodeID, err)
	}

	var p Podcast
	podcastName := job.PodcastID
	if err := db.Select("name").Where("id = ?", job.PodcastID).First(&p).Error; err == nil {
		podcastName = p.Name
	}
	metrics.RecordEpisodeDownload(podcastName, metrics.EpisodeDownloadSuccess)
	return nil
}

func applyFingerprintResult(db *gorm.DB, job *Job, result json.RawMessage) error {
	var r FingerprintJobResult
	if err := json.Unmarshal(result, &r); err != nil {
		return fmt.Errorf("parse fingerprint result: %w", err)
	}

	if err := db.Where("podcast_id = ? AND episode_id = ?", job.PodcastID, job.EpisodeID).
		Delete(&EpisodeFingerprint{}).Error; err != nil {
		return fmt.Errorf("clear existing fingerprints for episode %s: %w", job.EpisodeID, err)
	}

	if len(r.Chunks) == 0 {
		return nil
	}

	rows := make([]EpisodeFingerprint, 0, len(r.Chunks))
	for _, c := range r.Chunks {
		rows = append(rows, EpisodeFingerprint{
			PodcastID:  job.PodcastID,
			EpisodeID:  job.EpisodeID,
			StartSec:   c.StartSec,
			Hash:       HashBits(c.Hash),
			HashBucket: hashBucket(c.Hash),
		})
	}
	return db.CreateInBatches(rows, 200).Error
}

func applyTranscribeResult(db *gorm.DB, job *Job, result json.RawMessage) error {
	var r TranscribeJobResult
	if err := json.Unmarshal(result, &r); err != nil {
		return fmt.Errorf("parse transcribe result: %w", err)
	}

	t := EpisodeTranscript{
		PodcastID: job.PodcastID,
		EpisodeID: job.EpisodeID,
		Language:  r.Language,
		Text:      r.Text,
		Segments:  r.Segments,
	}
	if err := upsertEpisodeTranscript(db, &t); err != nil {
		return fmt.Errorf("save transcript for episode %s: %w", job.EpisodeID, err)
	}
	return nil
}

// RefreshJobGauges recomputes the pending/processing/failed job-queue gauges
// from current DB state. Run on a periodic background ticker (see
// cmd/server/main.go) rather than incrementally or synchronously per
// /metrics scrape: each call issues 12 COUNT queries against the jobs
// table, and under heavy worker load (many claim/complete requests
// contending for the same DB connection pool) that was slow enough to make
// /metrics scrapes miss Alloy's scrape timeout, causing intermittent gaps
// in queue-depth dashboards. Decoupling the refresh from the scrape path
// means a scrape is always just a fast in-memory read of the
// last-computed gauge values.
func RefreshJobGauges(db *gorm.DB) {
	for _, jobType := range []JobType{JobTypeDownload, JobTypeFingerprint, JobTypeDetectAds, JobTypeTranscribe} {
		metrics.PendingJobsGauge.WithLabelValues(string(jobType)).Set(countJobs(db, jobType, JobStatusPending))
		metrics.ProcessingJobsGauge.WithLabelValues(string(jobType)).Set(countJobs(db, jobType, JobStatusProcessing))
		metrics.FailedJobsGauge.WithLabelValues(string(jobType)).Set(countJobs(db, jobType, JobStatusFailed))
		metrics.DoneJobsGauge.WithLabelValues(string(jobType)).Set(countJobs(db, jobType, JobStatusDone))
	}
}

func countJobs(db *gorm.DB, jobType JobType, status JobStatus) float64 {
	var count int64
	if err := db.Model(&Job{}).Where("type = ? AND status = ?", jobType, status).Count(&count).Error; err != nil {
		klog.Errorf("error counting jobs (type=%s status=%s): %s", jobType, status, err)
		return 0
	}
	return float64(count)
}

// PendingJobCount returns the total number of jobs (across all types)
// currently pending. Used as the signal for KEDA's metrics-api scaler (see
// handlers.QueueLength) - a single direct COUNT query served straight from
// the app, rather than relying on a Prometheus scrape of /metrics and a
// subsequent Mimir query round-trip, which can briefly report stale/missing
// data (e.g. around a Recreate-strategy deploy of this single-replica app)
// and cause the worker fleet to flap.
func PendingJobCount(db *gorm.DB) (int64, error) {
	var count int64
	if err := db.Model(&Job{}).Where("status = ?", JobStatusPending).Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}
