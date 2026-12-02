package podcast

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnqueueDownloadJob_IsIdempotentWhilePending(t *testing.T) {
	db := openTestDB(t)

	require.NoError(t, EnqueueDownloadJob(db, "pod1", "ep1", 0))
	require.NoError(t, EnqueueDownloadJob(db, "pod1", "ep1", 0))

	var count int64
	require.NoError(t, db.Model(&Job{}).Where("podcast_id = ? AND episode_id = ? AND type = ?", "pod1", "ep1", JobTypeDownload).Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

func TestEnqueueMissingFingerprintJobs(t *testing.T) {
	db := openTestDB(t)
	p := NewPodcastObj()
	p.Id = "pod1"
	p.Name = "Pod One"
	p.Episodes = []*Episode{
		// ep1: downloaded, already fingerprinted - should be skipped.
		{PodcastID: "pod1", Id: "ep1", AudioFile: "ep1.mp3"},
		// ep2: downloaded, no fingerprint data yet - should be enqueued.
		{PodcastID: "pod1", Id: "ep2", AudioFile: "ep2.mp3"},
		// ep3: downloaded, previously had a fingerprint job fail - should
		// still be enqueued (retried), since it has no fingerprint rows.
		{PodcastID: "pod1", Id: "ep3", AudioFile: "ep3.mp3"},
		// ep4: not downloaded yet (no audio file) - should be skipped.
		{PodcastID: "pod1", Id: "ep4", AudioFile: ""},
	}
	require.NoError(t, p.SavePodcastMetadata(Config{FileHome: t.TempDir()}, db))
	for _, ep := range p.Episodes {
		require.NoError(t, db.Save(ep).Error)
	}

	require.NoError(t, db.Create(&EpisodeFingerprint{PodcastID: "pod1", EpisodeID: "ep1", StartSec: 0, Hash: 1}).Error)
	require.NoError(t, db.Create(&Job{ID: "failed-job", Type: JobTypeFingerprint, PodcastID: "pod1", EpisodeID: "ep3", Status: JobStatusFailed}).Error)

	enqueued, err := EnqueueMissingFingerprintJobs(db)
	require.NoError(t, err)
	assert.Equal(t, 2, enqueued)

	var pending []Job
	require.NoError(t, db.Where("type = ? AND status = ?", JobTypeFingerprint, JobStatusPending).Find(&pending).Error)
	gotEpisodes := make([]string, 0, len(pending))
	for _, j := range pending {
		gotEpisodes = append(gotEpisodes, j.EpisodeID)
	}
	assert.ElementsMatch(t, []string{"ep2", "ep3"}, gotEpisodes)

	// Calling again should be a no-op now that both are pending.
	enqueued, err = EnqueueMissingFingerprintJobs(db)
	require.NoError(t, err)
	assert.Equal(t, 0, enqueued)
}

func TestEnqueueMissingTranscribeJobs(t *testing.T) {
	db := openTestDB(t)
	p := NewPodcastObj()
	p.Id = "pod1"
	p.Name = "Pod One"
	p.Episodes = []*Episode{
		// ep1: downloaded, already transcribed - should be skipped.
		{PodcastID: "pod1", Id: "ep1", AudioFile: "ep1.mp3"},
		// ep2: downloaded, no transcript yet - should be enqueued.
		{PodcastID: "pod1", Id: "ep2", AudioFile: "ep2.mp3"},
		// ep3: downloaded, previously had a transcribe job fail - should
		// still be enqueued (retried), since it has no transcript row.
		{PodcastID: "pod1", Id: "ep3", AudioFile: "ep3.mp3"},
		// ep4: not downloaded yet (no audio file) - should be skipped.
		{PodcastID: "pod1", Id: "ep4", AudioFile: ""},
	}
	require.NoError(t, p.SavePodcastMetadata(Config{FileHome: t.TempDir()}, db))
	for _, ep := range p.Episodes {
		require.NoError(t, db.Save(ep).Error)
	}

	require.NoError(t, upsertEpisodeTranscript(db, &EpisodeTranscript{PodcastID: "pod1", EpisodeID: "ep1", Text: "hello"}))
	require.NoError(t, db.Create(&Job{ID: "failed-job", Type: JobTypeTranscribe, PodcastID: "pod1", EpisodeID: "ep3", Status: JobStatusFailed}).Error)

	enqueued, err := EnqueueMissingTranscribeJobs(db)
	require.NoError(t, err)
	assert.Equal(t, 2, enqueued)

	var pending []Job
	require.NoError(t, db.Where("type = ? AND status = ?", JobTypeTranscribe, JobStatusPending).Find(&pending).Error)
	gotEpisodes := make([]string, 0, len(pending))
	for _, j := range pending {
		gotEpisodes = append(gotEpisodes, j.EpisodeID)
	}
	assert.ElementsMatch(t, []string{"ep2", "ep3"}, gotEpisodes)

	// Calling again should be a no-op now that both are pending.
	enqueued, err = EnqueueMissingTranscribeJobs(db)
	require.NoError(t, err)
	assert.Equal(t, 0, enqueued)
}

func TestClaimJob_ReturnsNewestEpisodeFirstAndMarksProcessing(t *testing.T) {
	db := openTestDB(t)

	// ep1 is the older episode (lower publish timestamp) but enqueued
	// first; ep2 is the newer episode enqueued second. The newer episode
	// should still be claimed first.
	require.NoError(t, EnqueueDownloadJob(db, "pod1", "ep1", 1000))
	require.NoError(t, EnqueueDownloadJob(db, "pod1", "ep2", 2000))

	job, err := ClaimJob(db, []JobType{JobTypeDownload}, "worker-1")
	require.NoError(t, err)
	require.NotNil(t, job)
	assert.Equal(t, "ep2", job.EpisodeID)
	assert.Equal(t, JobStatusProcessing, job.Status)
	assert.Equal(t, "worker-1", job.ClaimedBy)
	assert.Equal(t, 1, job.Attempts)

	// The claimed job should no longer be claimable by another worker.
	job2, err := ClaimJob(db, []JobType{JobTypeDownload}, "worker-2")
	require.NoError(t, err)
	require.NotNil(t, job2)
	assert.Equal(t, "ep1", job2.EpisodeID)

	job3, err := ClaimJob(db, []JobType{JobTypeDownload}, "worker-3")
	require.NoError(t, err)
	assert.Nil(t, job3)
}

func TestClaimJob_RequeuesStuckJob(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, EnqueueDownloadJob(db, "pod1", "ep1", 0))

	job, err := ClaimJob(db, []JobType{JobTypeDownload}, "worker-1")
	require.NoError(t, err)
	require.NotNil(t, job)

	// requeueStuckJobs is throttled (see requeueStuckJobsInterval) and its
	// last-run time is process-global, so force it to run again on the next
	// ClaimJob call below regardless of what other tests ran recently.
	requeueStuckJobsMu.Lock()
	requeueStuckJobsLastRun = time.Time{}
	requeueStuckJobsMu.Unlock()

	// Simulate a worker that claimed the job long ago and crashed.
	staleTime := time.Now().Add(-2 * jobLeaseTimeout)
	require.NoError(t, db.Model(&Job{}).Where("id = ?", job.ID).Update("claimed_at", staleTime).Error)

	job2, err := ClaimJob(db, []JobType{JobTypeDownload}, "worker-2")
	require.NoError(t, err)
	require.NotNil(t, job2)
	assert.Equal(t, job.ID, job2.ID)
	assert.Equal(t, "worker-2", job2.ClaimedBy)
}

// TestClaimJob_ConcurrentWorkersNeverDoubleClaim exercises ClaimJob under
// real concurrent PostgreSQL transactions (many goroutines sharing one
// connection pool, each racing to claim from the same pending-job backlog).
// This is the scenario SQLite could only make "safe" by serializing every
// writer - under Postgres MVCC, a plain SELECT-then-UPDATE would let two
// transactions read the same pending row before either commits, double-
// claiming it. ClaimJob's FOR UPDATE SKIP LOCKED (see job.go) is what
// prevents that; this test would fail intermittently without it.
func TestClaimJob_ConcurrentWorkersNeverDoubleClaim(t *testing.T) {
	db := openTestDB(t)

	const jobs = 40
	for i := 0; i < jobs; i++ {
		require.NoError(t, EnqueueDownloadJob(db, "pod1", fmt.Sprintf("ep%d", i), 0))
	}

	const workers = 8
	var wg sync.WaitGroup
	claimedIDs := make(chan string, jobs*2)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for {
				job, err := ClaimJob(db, []JobType{JobTypeDownload}, fmt.Sprintf("worker-%d", workerID))
				assert.NoError(t, err)
				if job == nil {
					return
				}
				claimedIDs <- job.ID
			}
		}(w)
	}
	wg.Wait()
	close(claimedIDs)

	seen := make(map[string]int)
	for id := range claimedIDs {
		seen[id]++
	}
	assert.Len(t, seen, jobs, "expected every job claimed exactly once")
	for id, count := range seen {
		assert.Equal(t, 1, count, "job %s was claimed %d times", id, count)
	}
}

func TestCompleteJob_DownloadSuccess_UpdatesEpisodeAndChainsFingerprintJob(t *testing.T) {
	db := openTestDB(t)
	p := NewPodcastObj()
	p.Id = "pod1"
	p.Name = "Pod One"
	p.Episodes = []*Episode{{PodcastID: "pod1", Id: "ep1", AudioFile: "http://example.com/ep1.mp3"}}
	require.NoError(t, p.SavePodcastMetadata(Config{FileHome: t.TempDir()}, db))
	for _, ep := range p.Episodes {
		require.NoError(t, db.Save(ep).Error)
	}

	require.NoError(t, EnqueueDownloadJob(db, "pod1", "ep1", 0))
	job, err := ClaimJob(db, []JobType{JobTypeDownload}, "worker-1")
	require.NoError(t, err)
	require.NotNil(t, job)

	result, err := json.Marshal(DownloadJobResult{LocalFilename: "ep1.mp3", LengthSeconds: 123})
	require.NoError(t, err)

	require.NoError(t, CompleteJob(db, job.ID, true, "", result))

	var ep Episode
	require.NoError(t, db.Where("podcast_id = ? AND id = ?", "pod1", "ep1").First(&ep).Error)
	assert.Equal(t, "ep1.mp3", ep.AudioFile)
	assert.Equal(t, int64(123), ep.Length)

	var doneJob Job
	require.NoError(t, db.First(&doneJob, "id = ?", job.ID).Error)
	assert.Equal(t, JobStatusDone, doneJob.Status)

	var fpCount int64
	require.NoError(t, db.Model(&Job{}).Where("type = ? AND episode_id = ? AND status = ?", JobTypeFingerprint, "ep1", JobStatusPending).Count(&fpCount).Error)
	assert.Equal(t, int64(1), fpCount, "expected a fingerprint job to be chained after download success")

	var transcribeCount int64
	require.NoError(t, db.Model(&Job{}).Where("type = ? AND episode_id = ? AND status = ?", JobTypeTranscribe, "ep1", JobStatusPending).Count(&transcribeCount).Error)
	assert.Equal(t, int64(1), transcribeCount, "expected a transcribe job to be chained (in parallel with fingerprinting) after download success")
}

func TestCompleteJob_FingerprintSuccess_WritesChunksIdempotently(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, EnqueueFingerprintJob(db, "pod1", "ep1", 0))
	job, err := ClaimJob(db, []JobType{JobTypeFingerprint}, "worker-1")
	require.NoError(t, err)
	require.NotNil(t, job)

	result, err := json.Marshal(FingerprintJobResult{Chunks: []FingerprintChunk{
		// A hash with the high bit set reproduces a real SQLite driver
		// failure ("uint64 values with high bit set are not supported")
		// unless EpisodeFingerprint.Hash is stored via HashBits.
		{StartSec: 0, Hash: 0xFFFFFFFFFFFFFFFF},
		{StartSec: 2, Hash: 2},
	}})
	require.NoError(t, err)
	require.NoError(t, CompleteJob(db, job.ID, true, "", result))

	var count int64
	require.NoError(t, db.Model(&EpisodeFingerprint{}).Where("episode_id = ?", "ep1").Count(&count).Error)
	assert.Equal(t, int64(2), count)

	var highBitFP EpisodeFingerprint
	require.NoError(t, db.Where("episode_id = ? AND start_sec = ?", "ep1", float64(0)).First(&highBitFP).Error)
	assert.Equal(t, uint64(0xFFFFFFFFFFFFFFFF), highBitFP.Hash.Uint64())

	// Re-running fingerprinting for the same episode should replace, not
	// duplicate, prior chunks (idempotent re-runs / backfill).
	require.NoError(t, EnqueueFingerprintJob(db, "pod1", "ep1", 0))
	job2, err := ClaimJob(db, []JobType{JobTypeFingerprint}, "worker-2")
	require.NoError(t, err)
	require.NotNil(t, job2)

	result2, err := json.Marshal(FingerprintJobResult{Chunks: []FingerprintChunk{{StartSec: 0, Hash: 42}}})
	require.NoError(t, err)
	require.NoError(t, CompleteJob(db, job2.ID, true, "", result2))

	require.NoError(t, db.Model(&EpisodeFingerprint{}).Where("episode_id = ?", "ep1").Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

func TestCompleteJob_FingerprintSuccess_SetsHashBucketAndChainsDetectAdsJob(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, EnqueueFingerprintJob(db, "pod1", "ep1", 0))
	job, err := ClaimJob(db, []JobType{JobTypeFingerprint}, "worker-1")
	require.NoError(t, err)
	require.NotNil(t, job)

	result, err := json.Marshal(FingerprintJobResult{Chunks: []FingerprintChunk{{StartSec: 0, Hash: 0xABCDEF0123456789}}})
	require.NoError(t, err)
	require.NoError(t, CompleteJob(db, job.ID, true, "", result))

	var saved EpisodeFingerprint
	require.NoError(t, db.Where("episode_id = ?", "ep1").First(&saved).Error)
	assert.Equal(t, hashBucket(0xABCDEF0123456789), saved.HashBucket)

	var detectCount int64
	require.NoError(t, db.Model(&Job{}).Where("type = ? AND episode_id = ? AND status = ?", JobTypeDetectAds, "ep1", JobStatusPending).Count(&detectCount).Error)
	assert.Equal(t, int64(1), detectCount, "expected a detect_ads job to be chained after fingerprint success")
}

func TestCompleteJob_TranscribeSuccess_UpsertsTranscript(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, EnqueueTranscribeJob(db, "pod1", "ep1", 0))
	job, err := ClaimJob(db, []JobType{JobTypeTranscribe}, "worker-1")
	require.NoError(t, err)
	require.NotNil(t, job)

	result, err := json.Marshal(TranscribeJobResult{
		Language: "en",
		Text:     "hello world",
		Segments: []TranscriptSegment{{Index: 0, StartMs: 0, EndMs: 1000, Text: "hello world"}},
	})
	require.NoError(t, err)
	require.NoError(t, CompleteJob(db, job.ID, true, "", result))

	transcript, err := GetEpisodeTranscript(db, "pod1", "ep1")
	require.NoError(t, err)
	assert.Equal(t, "en", transcript.Language)
	assert.Equal(t, "hello world", transcript.Text)
	require.Len(t, transcript.Segments, 1)
	assert.Equal(t, int64(1000), transcript.Segments[0].EndMs)

	// Re-running transcription for the same episode should replace, not
	// duplicate, the prior row (idempotent re-runs / backfill / model
	// upgrades).
	require.NoError(t, EnqueueTranscribeJob(db, "pod1", "ep1", 0))
	job2, err := ClaimJob(db, []JobType{JobTypeTranscribe}, "worker-2")
	require.NoError(t, err)
	require.NotNil(t, job2)

	result2, err := json.Marshal(TranscribeJobResult{Language: "en", Text: "updated text"})
	require.NoError(t, err)
	require.NoError(t, CompleteJob(db, job2.ID, true, "", result2))

	var count int64
	require.NoError(t, db.Model(&EpisodeTranscript{}).Where("episode_id = ?", "ep1").Count(&count).Error)
	assert.Equal(t, int64(1), count)

	transcript, err = GetEpisodeTranscript(db, "pod1", "ep1")
	require.NoError(t, err)
	assert.Equal(t, "updated text", transcript.Text)
}

func TestCompleteJob_DetectAdsSuccess_NeedsNoResultPayload(t *testing.T) {
	db := openTestDB(t)
	_, err := enqueueJob(db, JobTypeDetectAds, "pod1", "ep1", 0)
	require.NoError(t, err)

	job, err := ClaimJob(db, []JobType{JobTypeDetectAds}, "main-app")
	require.NoError(t, err)
	require.NotNil(t, job)

	require.NoError(t, CompleteJob(db, job.ID, true, "", nil))

	var doneJob Job
	require.NoError(t, db.First(&doneJob, "id = ?", job.ID).Error)
	assert.Equal(t, JobStatusDone, doneJob.Status)
}

func TestCompleteJob_FailureRequeuesUntilMaxAttempts(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, EnqueueDownloadJob(db, "pod1", "ep1", 0))

	var jobID string
	for i := 0; i < jobMaxAttempts; i++ {
		job, err := ClaimJob(db, []JobType{JobTypeDownload}, "worker-1")
		require.NoError(t, err)
		require.NotNil(t, job, "attempt %d", i)
		jobID = job.ID
		require.NoError(t, CompleteJob(db, job.ID, false, "boom", nil))
	}

	var finalJob Job
	require.NoError(t, db.First(&finalJob, "id = ?", jobID).Error)
	assert.Equal(t, JobStatusFailed, finalJob.Status)
	assert.Equal(t, jobMaxAttempts, finalJob.Attempts)

	// Failed jobs are no longer claimable.
	job, err := ClaimJob(db, []JobType{JobTypeDownload}, "worker-2")
	require.NoError(t, err)
	assert.Nil(t, job)
}

func TestPendingJobCount(t *testing.T) {
	db := openTestDB(t)

	count, err := PendingJobCount(db)
	require.NoError(t, err)
	assert.Equal(t, int64(0), count)

	require.NoError(t, EnqueueDownloadJob(db, "pod1", "ep1", 0))
	require.NoError(t, EnqueueFingerprintJob(db, "pod1", "ep2", 0))

	count, err = PendingJobCount(db)
	require.NoError(t, err)
	assert.Equal(t, int64(2), count, "should count pending jobs across all types")

	// Claiming a job moves it to processing, so it should no longer count.
	job, err := ClaimJob(db, []JobType{JobTypeDownload}, "worker-1")
	require.NoError(t, err)
	require.NotNil(t, job)

	count, err = PendingJobCount(db)
	require.NoError(t, err)
	assert.Equal(t, int64(1), count)
}

func TestClaimJob_PrioritizesDownloadsOverEnrichment(t *testing.T) {
	db := openTestDB(t)

	// Enrichment jobs for an older episode must still lose to a download
	// for a newer one, regardless of enqueue order.
	require.NoError(t, EnqueueTranscribeJob(db, "pod1", "ep1", 1000))
	require.NoError(t, EnqueueFingerprintJob(db, "pod1", "ep2", 2000))
	require.NoError(t, EnqueueDownloadJob(db, "pod1", "ep3", 500))

	all := []JobType{JobTypeDownload, JobTypeFingerprint, JobTypeTranscribe}
	job, err := ClaimJob(db, all, "worker-1")
	require.NoError(t, err)
	require.NotNil(t, job)
	assert.Equal(t, JobTypeDownload, job.Type)
	assert.Equal(t, JobPriorityHigh, job.Priority)

	// Equal-priority low jobs fall back to newest-episode-first.
	job, err = ClaimJob(db, all, "worker-1")
	require.NoError(t, err)
	require.NotNil(t, job)
	assert.Equal(t, "ep2", job.EpisodeID)
	assert.Equal(t, JobPriorityLow, job.Priority)
}

func TestBackfillJobPriorities(t *testing.T) {
	db := openTestDB(t)

	require.NoError(t, EnqueueDownloadJob(db, "pod1", "ep1", 0))
	// Simulate a job enqueued before the priority column existed.
	require.NoError(t, db.Model(&Job{}).Where("1 = 1").Update("priority", 0).Error)

	require.NoError(t, BackfillJobPriorities(db))

	var job Job
	require.NoError(t, db.First(&job).Error)
	assert.Equal(t, JobPriorityHigh, job.Priority)
	assert.False(t, db.Migrator().HasIndex(&Job{}, "idx_job_status_created"))
	assert.True(t, db.Migrator().HasIndex(&Job{}, "idx_job_status_priority_published"))
}

func TestBackfillJobEpisodePublishedAt(t *testing.T) {
	db := openTestDB(t)
	p := NewPodcastObj()
	p.Id = "pod1"
	p.Name = "Pod One"
	p.Episodes = []*Episode{
		{PodcastID: "pod1", Id: "ep1", PublishTimestamp: 1234},
	}
	require.NoError(t, p.SavePodcastMetadata(Config{FileHome: t.TempDir()}, db))
	for _, ep := range p.Episodes {
		require.NoError(t, db.Save(ep).Error)
	}

	// Simulate a job enqueued before the episode_published_at column
	// existed (AutoMigrate would default it to 0).
	require.NoError(t, EnqueueDownloadJob(db, "pod1", "ep1", 0))

	require.NoError(t, BackfillJobEpisodePublishedAt(db))

	var job Job
	require.NoError(t, db.First(&job).Error)
	assert.Equal(t, int64(1234), job.EpisodePublishedAt)
}

// TestInitDB_LegacyNullEpisodePublishedAt reproduces a production schema
// where jobs.episode_published_at was nullable and jobs predating the
// column held NULL. PostgreSQL sorts NULLs first under DESC, so those jobs
// were claimed ahead of every correctly-dated one. Re-running InitDB must
// make the column NOT NULL, backfill real dates from the episodes, and
// restore newest-episode-first claiming.
func TestInitDB_LegacyNullEpisodePublishedAt(t *testing.T) {
	db, dsn := openTestDBWithDSN(t)

	p := NewPodcastObj()
	p.Id = "pod1"
	p.Name = "Pod One"
	p.Episodes = []*Episode{
		{PodcastID: "pod1", Id: "old", PublishTimestamp: 1000},
		{PodcastID: "pod1", Id: "new", PublishTimestamp: 3000},
		{PodcastID: "pod1", Id: "mid", PublishTimestamp: 2000},
	}
	require.NoError(t, p.SavePodcastMetadata(Config{FileHome: t.TempDir()}, db))
	for _, ep := range p.Episodes {
		require.NoError(t, db.Save(ep).Error)
	}
	for _, id := range []string{"old", "new", "mid"} {
		require.NoError(t, EnqueueTranscribeJob(db, "pod1", id, 0))
	}

	// Recreate the legacy column shape, with the "old" and "mid" jobs
	// holding NULL and "new" correctly populated.
	require.NoError(t, db.Exec(`ALTER TABLE jobs ALTER COLUMN episode_published_at DROP NOT NULL, ALTER COLUMN episode_published_at DROP DEFAULT`).Error)
	require.NoError(t, db.Exec(`UPDATE jobs SET episode_published_at = NULL WHERE episode_id IN ('old', 'mid')`).Error)
	require.NoError(t, db.Exec(`UPDATE jobs SET episode_published_at = 3000 WHERE episode_id = 'new'`).Error)

	// Sanity check: under the legacy shape a NULL job is claimed first.
	var first Job
	require.NoError(t, db.Where("status = ?", JobStatusPending).Order("priority DESC, episode_published_at DESC").Take(&first).Error)
	require.NotEqual(t, "new", first.EpisodeID)

	db2, err := InitDB(dsn, 4)
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db2.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	var nullable string
	require.NoError(t, db2.Raw(`SELECT is_nullable FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'jobs' AND column_name = 'episode_published_at'`).Scan(&nullable).Error)
	assert.Equal(t, "NO", nullable)

	var got []string
	for i := 0; i < 3; i++ {
		job, err := ClaimJob(db2, []JobType{JobTypeTranscribe}, "worker-1")
		require.NoError(t, err)
		require.NotNil(t, job)
		got = append(got, job.EpisodeID)
	}
	assert.Equal(t, []string{"new", "mid", "old"}, got)
}
