package podcast

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// testDatabaseDSN is the base PostgreSQL connection string tests connect
// with. Override via LOCAL_PODCASTS_TEST_DATABASE_URL (CI sets this to its
// postgres service container); defaults to a local dev Postgres on 5433
// (see docker-compose.yml / README).
func testDatabaseDSN() string {
	if dsn := os.Getenv("LOCAL_PODCASTS_TEST_DATABASE_URL"); dsn != "" {
		return dsn
	}
	return "postgres://postgres:postgres@localhost:5433/local_podcasts_test?sslmode=disable"
}

// openTestDB opens a connection to a real PostgreSQL database (tests need
// genuine Postgres semantics - e.g. ClaimJob's FOR UPDATE SKIP LOCKED
// concurrency behavior - that a fake/in-memory DB can't reproduce), isolated
// into its own schema so tests never see another test's rows. The schema is
// dropped on test cleanup.
func openTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, _ := openTestDBWithDSN(t)
	return db
}

// openTestDBWithDSN is openTestDB, also returning the schema-scoped DSN so a
// test can re-run InitDB (i.e. the startup migrations) against the same
// data.
func openTestDBWithDSN(t *testing.T) (*gorm.DB, string) {
	t.Helper()

	schema := "test_" + strings.ReplaceAll(uuid.NewString(), "-", "_")
	sep := "?"
	if strings.Contains(testDatabaseDSN(), "?") {
		sep = "&"
	}
	dsn := fmt.Sprintf("%s%ssearch_path=%s", testDatabaseDSN(), sep, schema)

	setup, err := gorm.Open(postgres.Open(testDatabaseDSN()))
	require.NoError(t, err, "connect to test postgres at %s (see LOCAL_PODCASTS_TEST_DATABASE_URL)", testDatabaseDSN())
	require.NoError(t, setup.Exec(fmt.Sprintf("CREATE SCHEMA %q", schema)).Error)
	t.Cleanup(func() {
		_ = setup.Exec(fmt.Sprintf("DROP SCHEMA %q CASCADE", schema)).Error
		sqlDB, err := setup.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
	})

	db, err := InitDB(dsn, 4)
	require.NoError(t, err)
	t.Cleanup(func() {
		sqlDB, err := db.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
	})
	return db, dsn
}

func mustParseRss(t *testing.T, data, url string) *Podcast {
	t.Helper()
	p, err := parsePodcastRss(data, url)
	require.NoError(t, err)
	return p
}

func tempConfig(t *testing.T) Config {
	t.Helper()
	return Config{FileHome: t.TempDir()}
}

// savePodcast is a test convenience that replaces the remote image URL so
// SavePodcastMetadata does not attempt a real HTTP request.
func savePodcast(t *testing.T, p *Podcast, config Config, db *gorm.DB) {
	t.Helper()
	if p.ImageFile == "" || len(p.ImageFile) > 4 && p.ImageFile[:4] == "http" {
		p.ImageFile = "image.jpg"
	}
	require.NoError(t, p.SavePodcastMetadata(config, db))
}

// ---------------------------------------------------------------------------
// DB init
// ---------------------------------------------------------------------------

func TestInitDB(t *testing.T) {
	db := openTestDB(t)
	require.NotNil(t, db)

	var podcastCount, episodeCount int64
	require.NoError(t, db.Model(&Podcast{}).Count(&podcastCount).Error)
	require.NoError(t, db.Model(&Episode{}).Count(&episodeCount).Error)
	assert.Equal(t, int64(0), podcastCount)
	assert.Equal(t, int64(0), episodeCount)
}

// ---------------------------------------------------------------------------
// SavePodcastMetadata
// ---------------------------------------------------------------------------

func TestSavePodcastMetadata(t *testing.T) {
	db := openTestDB(t)
	config := tempConfig(t)
	p := mustParseRss(t, testData, "https://test123")
	savePodcast(t, p, config, db)

	// Podcast directory created.
	_, err := os.Stat(filepath.Join(config.FileHome, p.Id))
	assert.NoError(t, err)

	var pCount, eCount int64
	require.NoError(t, db.Model(&Podcast{}).Count(&pCount).Error)
	require.NoError(t, db.Model(&Episode{}).Count(&eCount).Error)
	assert.Equal(t, int64(1), pCount)
	assert.Equal(t, int64(2), eCount)
}

func TestSavePodcastMetadata_Upsert(t *testing.T) {
	db := openTestDB(t)
	config := tempConfig(t)
	p := mustParseRss(t, testData, "https://test123")
	savePodcast(t, p, config, db)

	p.Name = "Updated Name"
	require.NoError(t, p.SavePodcastMetadata(config, db))

	var count int64
	require.NoError(t, db.Model(&Podcast{}).Count(&count).Error)
	assert.Equal(t, int64(1), count)

	var saved Podcast
	require.NoError(t, db.First(&saved, "id = ?", p.Id).Error)
	assert.Equal(t, "Updated Name", saved.Name)
}

// TestSavePodcastMetadata_DoesNotClobberConcurrentDownload is a regression
// test for a race between Update()'s (RSS-fetch-bound, so potentially slow)
// in-memory Podcast snapshot and a concurrent download job completing for
// one of its episodes. Before this fix, SavePodcastMetadata blindly
// db.Save()'d every in-memory Episode (via syncNewData's merged snapshot),
// so if a download completed (setting AudioFile to a local filename) after
// the snapshot was taken but before this save ran, the save would silently
// revert AudioFile back to the pre-download URL — leaving the episode
// permanently stuck (nothing else re-triggers a download for an episode
// whose AudioFile already looks like a URL... other than another Update()
// cycle repeating the same clobber forever).
func TestSavePodcastMetadata_DoesNotClobberConcurrentDownload(t *testing.T) {
	db := openTestDB(t)
	config := tempConfig(t)

	p := mustParseRss(t, testData, "https://test123")
	savePodcast(t, p, config, db)
	require.Len(t, p.Episodes, 2)

	target := p.Episodes[0]
	originalRSSURL := target.AudioFile // AudioFile == RSSAudioURL at first save

	// Simulate a download job completing for this episode directly in the
	// DB - exactly what podcast.applyDownloadResult does on success.
	require.NoError(t, db.Model(&Episode{}).
		Where("podcast_id = ? AND id = ?", target.PodcastID, target.Id).
		Updates(map[string]interface{}{
			"audio_file": "local-file.mp3",
			"length":     int64(1234),
		}).Error)

	// Build a stale snapshot like Update() would have taken *before* that
	// download completed: a fresh RSS parse (so AudioFile is still the
	// original URL) with preExistingEpisodeIDs populated as syncNewData
	// would for a podcast that already has both episodes.
	stale := mustParseRss(t, testData, "https://test123")
	stale.Id = p.Id
	stale.preExistingEpisodeIDs = map[string]struct{}{
		p.Episodes[0].Id: {},
		p.Episodes[1].Id: {},
	}
	for _, ep := range stale.Episodes {
		ep.PodcastID = p.Id
	}

	require.NoError(t, stale.SavePodcastMetadata(config, db))

	var saved Episode
	require.NoError(t, db.Where("podcast_id = ? AND id = ?", target.PodcastID, target.Id).First(&saved).Error)
	assert.Equal(t, "local-file.mp3", saved.AudioFile, "stale RSS sync must not revert a concurrently-completed download")
	assert.Equal(t, int64(1234), saved.Length, "stale RSS sync must not revert a concurrently-completed download's length")
	assert.Equal(t, originalRSSURL, saved.RSSAudioURL, "RSSAudioURL is unaffected either way in this scenario")
	// RSS-sourced metadata should still sync normally for existing episodes.
	assert.Equal(t, target.Name, saved.Name)
}

// ---------------------------------------------------------------------------
// GetPodcast
// ---------------------------------------------------------------------------

func TestGetPodcast(t *testing.T) {
	db := openTestDB(t)
	config := tempConfig(t)
	pw := NewPodcastWatcher(config, db)

	p := mustParseRss(t, testData, "https://test123")
	savePodcast(t, p, config, db)

	got, err := pw.GetPodcast(p.Id)
	require.NoError(t, err)
	assert.Equal(t, p.Id, got.Id)
	assert.Equal(t, "Dan Carlin's Hardcore History", got.Name)
	assert.Equal(t, 2, len(got.Episodes))
	require.NotNil(t, got.LatestEpisode)
	// Show 67 has the highest publish timestamp.
	assert.Equal(t, int64(1623165635), got.LatestEpisode.PublishTimestamp)
}

func TestGetPodcast_EpisodesSortedByTimestamp(t *testing.T) {
	db := openTestDB(t)
	config := tempConfig(t)
	pw := NewPodcastWatcher(config, db)

	p := mustParseRss(t, testData, "https://test123")
	savePodcast(t, p, config, db)

	got, err := pw.GetPodcast(p.Id)
	require.NoError(t, err)
	require.Equal(t, 2, len(got.Episodes))
	assert.True(t, got.Episodes[0].PublishTimestamp >= got.Episodes[1].PublishTimestamp)
}

func TestGetPodcast_NotFound(t *testing.T) {
	db := openTestDB(t)
	pw := NewPodcastWatcher(tempConfig(t), db)
	_, err := pw.GetPodcast("doesnotexist")
	assert.Error(t, err)
}

// ---------------------------------------------------------------------------
// GetEpisode & ListEpisodesPage
// ---------------------------------------------------------------------------

func TestGetEpisode(t *testing.T) {
	db := openTestDB(t)
	config := tempConfig(t)
	pw := NewPodcastWatcher(config, db)

	p := mustParseRss(t, testData, "https://test123")
	savePodcast(t, p, config, db)

	got, err := pw.GetEpisode(p.Id, p.Episodes[0].Id)
	require.NoError(t, err)
	assert.Equal(t, p.Episodes[0].Id, got.Id)
	assert.Equal(t, p.Episodes[0].Name, got.Name)
}

func TestGetEpisode_NotFound(t *testing.T) {
	db := openTestDB(t)
	config := tempConfig(t)
	pw := NewPodcastWatcher(config, db)

	p := mustParseRss(t, testData, "https://test123")
	savePodcast(t, p, config, db)

	_, err := pw.GetEpisode(p.Id, "doesnotexist")
	assert.Error(t, err)
}

// seedEpisodes inserts n synthetic episodes directly for an existing
// podcast, with strictly decreasing publish timestamps (episode 0 newest),
// to exercise pagination/ordering without needing an n-episode RSS fixture.
func seedEpisodes(t *testing.T, db *gorm.DB, podcastID string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		ep := Episode{
			PodcastID:        podcastID,
			Id:               fmt.Sprintf("seed-ep-%03d", i),
			Name:             fmt.Sprintf("Seed Episode %d", i),
			PublishTimestamp: int64(1_700_000_000 - i), // decreasing: 0 is newest
		}
		require.NoError(t, db.Create(&ep).Error)
	}
}

func TestListEpisodesPage(t *testing.T) {
	db := openTestDB(t)
	config := tempConfig(t)
	pw := NewPodcastWatcher(config, db)

	p := mustParseRss(t, testData, "https://test123")
	savePodcast(t, p, config, db)
	seedEpisodes(t, db, p.Id, 25)

	// 2 from the RSS fixture + 25 seeded = 27 total.
	page1, total, err := pw.ListEpisodesPage(p.Id, 1, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(27), total)
	require.Len(t, page1, 10)
	// Newest-first: seeded timestamps (~1.7e9) are all newer than the RSS
	// fixture's latest episode (timestamp 1623165635), so seeded episodes
	// sort before it.
	assert.Equal(t, "seed-ep-000", page1[0].Id)
	assert.Equal(t, "seed-ep-009", page1[9].Id)

	page2, total2, err := pw.ListEpisodesPage(p.Id, 2, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(27), total2)
	require.Len(t, page2, 10)
	assert.Equal(t, "seed-ep-010", page2[0].Id)

	page3, total3, err := pw.ListEpisodesPage(p.Id, 3, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(27), total3)
	// Remaining: 27 - 20 = 7.
	assert.Len(t, page3, 7)
}

func TestListEpisodesPage_ClampsPageSize(t *testing.T) {
	db := openTestDB(t)
	config := tempConfig(t)
	pw := NewPodcastWatcher(config, db)

	p := mustParseRss(t, testData, "https://test123")
	savePodcast(t, p, config, db)
	seedEpisodes(t, db, p.Id, 5)

	episodes, _, err := pw.ListEpisodesPage(p.Id, 1, MaxEpisodePageSize+1000)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(episodes), MaxEpisodePageSize)

	// page < 1 and pageSize < 1 should fall back to sane defaults rather
	// than erroring or computing a negative offset.
	episodes, total, err := pw.ListEpisodesPage(p.Id, 0, 0)
	require.NoError(t, err)
	assert.Equal(t, int64(7), total)
	assert.Len(t, episodes, 7)
}

func TestGetEpisodeAudioFilePath(t *testing.T) {
	db := openTestDB(t)
	config := tempConfig(t)

	p := mustParseRss(t, testData, "https://test123")
	savePodcast(t, p, config, db)
	episodeID := p.Episodes[0].Id
	wantPath := filepath.Join(config.FileHome, p.Id, p.Episodes[0].AudioFile)

	// A single-row query directly against db stands in for readDB here -
	// the function itself is DB-pool-agnostic.
	gotPath, err := GetEpisodeAudioFilePath(db, config, p.Id, episodeID)
	require.NoError(t, err)
	assert.Equal(t, wantPath, gotPath)
}

func TestGetEpisodeAudioFilePath_NotFound(t *testing.T) {
	db := openTestDB(t)
	config := tempConfig(t)

	p := mustParseRss(t, testData, "https://test123")
	savePodcast(t, p, config, db)

	_, err := GetEpisodeAudioFilePath(db, config, p.Id, "doesnotexist")
	assert.Error(t, err)
}

// ---------------------------------------------------------------------------
// Podcast listing (direct DB queries - no in-memory cache)
// ---------------------------------------------------------------------------

// seedListingPodcast inserts a podcast whose episodes have the given publish
// timestamps directly into the DB.
func seedListingPodcast(t *testing.T, db *gorm.DB, id string, publishTimestamps ...int64) {
	t.Helper()
	require.NoError(t, db.Create(&Podcast{Id: id, Name: "Podcast " + id}).Error)
	for i, ts := range publishTimestamps {
		require.NoError(t, db.Create(&Episode{
			PodcastID:        id,
			Id:               fmt.Sprintf("%s-ep-%d", id, i),
			Name:             fmt.Sprintf("%s episode %d", id, i),
			PublishTimestamp: ts,
		}).Error)
	}
}

func podcastIDs(podcasts []Podcast) []string {
	ids := make([]string, len(podcasts))
	for i := range podcasts {
		ids[i] = podcasts[i].Id
	}
	return ids
}

func TestListPodcastRows_Empty(t *testing.T) {
	db := openTestDB(t)
	pw := NewPodcastWatcher(tempConfig(t), db)
	podcasts, err := pw.ListPodcastRows()
	require.NoError(t, err)
	assert.Empty(t, podcasts)
}

func TestListPodcastRows(t *testing.T) {
	db := openTestDB(t)
	config := tempConfig(t)
	pw := NewPodcastWatcher(config, db)

	p := mustParseRss(t, testData, "https://test123")
	savePodcast(t, p, config, db)

	podcasts, err := pw.ListPodcastRows()
	require.NoError(t, err)
	require.Len(t, podcasts, 1)
	assert.Equal(t, p.Id, podcasts[0].Id)
	assert.Empty(t, podcasts[0].Episodes, "rows only - the update worker loads episodes itself")
}

func TestListPodcastsPage_OrderingAndLatestEpisode(t *testing.T) {
	db := openTestDB(t)
	pw := NewPodcastWatcher(tempConfig(t), db)

	seedListingPodcast(t, db, "pod-a", 100, 50)
	seedListingPodcast(t, db, "pod-b", 300, 10)
	seedListingPodcast(t, db, "pod-c") // no episodes: sorts last
	seedListingPodcast(t, db, "pod-d", 200)

	first, total, err := pw.ListPodcastsPage(1, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(4), total)
	assert.Equal(t, []string{"pod-b", "pod-d"}, podcastIDs(first))
	require.NotNil(t, first[0].LatestEpisode)
	assert.Equal(t, int64(300), first[0].LatestEpisode.PublishTimestamp)
	assert.Empty(t, first[0].Episodes)

	second, _, err := pw.ListPodcastsPage(2, 2)
	require.NoError(t, err)
	assert.Equal(t, []string{"pod-a", "pod-c"}, podcastIDs(second))
	require.NotNil(t, second[0].LatestEpisode)
	assert.Equal(t, int64(100), second[0].LatestEpisode.PublishTimestamp)
	assert.Nil(t, second[1].LatestEpisode)

	past, _, err := pw.ListPodcastsPage(3, 2)
	require.NoError(t, err)
	assert.Empty(t, past)
}

func TestListPodcastsPage_SeesNewRowsImmediately(t *testing.T) {
	db := openTestDB(t)
	pw := NewPodcastWatcher(tempConfig(t), db)

	seedListingPodcast(t, db, "pod-a", 100)
	_, total, err := pw.ListPodcastsPage(1, 20)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)

	seedListingPodcast(t, db, "pod-b", 200)
	podcasts, total, err := pw.ListPodcastsPage(1, 20)
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	assert.Equal(t, []string{"pod-b", "pod-a"}, podcastIDs(podcasts))
}

func TestGetPodcastMetadata(t *testing.T) {
	db := openTestDB(t)
	pw := NewPodcastWatcher(tempConfig(t), db)

	seedListingPodcast(t, db, "pod-a", 100, 300, 200)
	seedListingPodcast(t, db, "pod-empty")

	got, err := pw.GetPodcastMetadata("pod-a")
	require.NoError(t, err)
	assert.Equal(t, "Podcast pod-a", got.Name)
	assert.Empty(t, got.Episodes)
	require.NotNil(t, got.LatestEpisode)
	assert.Equal(t, int64(300), got.LatestEpisode.PublishTimestamp)

	empty, err := pw.GetPodcastMetadata("pod-empty")
	require.NoError(t, err)
	assert.Nil(t, empty.LatestEpisode)

	_, err = pw.GetPodcastMetadata("doesnotexist")
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
}

func TestListPodcastsWithEpisodes(t *testing.T) {
	db := openTestDB(t)
	pw := NewPodcastWatcher(tempConfig(t), db)

	seedListingPodcast(t, db, "pod-a", 100, 300)
	seedListingPodcast(t, db, "pod-empty")
	seedListingPodcast(t, db, "pod-b", 400)

	podcasts, err := pw.ListPodcastsWithEpisodes()
	require.NoError(t, err)
	assert.Equal(t, []string{"pod-b", "pod-a", "pod-empty"}, podcastIDs(podcasts))
	require.Len(t, podcasts[1].Episodes, 2)
	assert.Equal(t, int64(300), podcasts[1].Episodes[0].PublishTimestamp, "episodes newest-first")
}

// TestSync_OnlyWritesChangedExistingEpisodes guards against the old
// behaviour of UPDATE-ing every existing episode row on every RSS sync, even
// when the feed hadn't changed (hundreds of thousands of writes per refresh
// cycle in production).
func TestSync_OnlyWritesChangedExistingEpisodes(t *testing.T) {
	db := openTestDB(t)
	config := tempConfig(t)
	pw := NewPodcastWatcher(config, db)

	p := mustParseRss(t, testData, "https://test123")
	savePodcast(t, p, config, db)
	require.Len(t, p.Episodes, 2)

	fresh, err := pw.loadPodcastForUpdate(p.Id)
	require.NoError(t, err)
	require.Len(t, fresh.Episodes, 2)

	unchanged, changed := fresh.Episodes[0], fresh.Episodes[1]
	feedReadOrder := changed.ReadOrder
	// Make the in-memory copy disagree with the feed, so syncNewData sees a
	// ReadOrder change for exactly this one episode.
	changed.ReadOrder = feedReadOrder + 100

	// A concurrent writer edits both rows after our snapshot was taken. If
	// the sync wrote an episode back, it would revert that row's name.
	for _, ep := range []*Episode{unchanged, changed} {
		require.NoError(t, db.Model(&Episode{}).
			Where("podcast_id = ? AND id = ?", p.Id, ep.Id).
			Update("name", "edited concurrently").Error)
	}

	require.NoError(t, fresh.syncNewData(testData))
	assert.Equal(t, map[string]struct{}{changed.Id: {}}, fresh.feedChangedEpisodeIDs)
	require.NoError(t, fresh.SavePodcastMetadata(config, db))

	var gotUnchanged, gotChanged Episode
	require.NoError(t, db.Where("podcast_id = ? AND id = ?", p.Id, unchanged.Id).First(&gotUnchanged).Error)
	require.NoError(t, db.Where("podcast_id = ? AND id = ?", p.Id, changed.Id).First(&gotChanged).Error)

	assert.Equal(t, "edited concurrently", gotUnchanged.Name, "unchanged episode must not be rewritten")
	assert.Equal(t, feedReadOrder, gotChanged.ReadOrder, "changed episode's new ReadOrder must be persisted")
}

// ---------------------------------------------------------------------------
// MigrateFromFiles
// ---------------------------------------------------------------------------

func TestMigrateFromFiles_ImportsJSON(t *testing.T) {
	db := openTestDB(t)
	config := tempConfig(t)

	p := mustParseRss(t, testData, "https://test123")
	p.ImageFile = "image.jpg"

	podcastDir := filepath.Join(config.FileHome, p.Id)
	require.NoError(t, os.Mkdir(podcastDir, 0764))
	data, err := json.MarshalIndent(p, "", " ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(podcastDir, podcastInfoFilename), data, 0644))

	require.NoError(t, MigrateFromFiles(config, db))

	var pCount, eCount int64
	require.NoError(t, db.Model(&Podcast{}).Count(&pCount).Error)
	require.NoError(t, db.Model(&Episode{}).Count(&eCount).Error)
	assert.Equal(t, int64(1), pCount)
	assert.Equal(t, int64(2), eCount)
}

func TestMigrateFromFiles_SkipsWhenRowsExist(t *testing.T) {
	db := openTestDB(t)
	config := tempConfig(t)

	// Pre-seed the DB.
	p := mustParseRss(t, testData, "https://test123")
	savePodcast(t, p, config, db)

	// Write a different podcast to disk — should be ignored.
	p2Dir := filepath.Join(config.FileHome, "aabb1234aabb1234")
	require.NoError(t, os.Mkdir(p2Dir, 0764))
	p2 := mustParseRss(t, testDataWithUpdate, "https://other")
	p2.Id = "aabb1234aabb1234"
	data, _ := json.MarshalIndent(p2, "", " ")
	require.NoError(t, os.WriteFile(filepath.Join(p2Dir, podcastInfoFilename), data, 0644))

	require.NoError(t, MigrateFromFiles(config, db))

	var count int64
	require.NoError(t, db.Model(&Podcast{}).Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

func TestMigrateFromFiles_SkipsNonAlphanumericDirs(t *testing.T) {
	db := openTestDB(t)
	config := tempConfig(t)

	require.NoError(t, os.Mkdir(filepath.Join(config.FileHome, "user_data"), 0764))
	require.NoError(t, os.Mkdir(filepath.Join(config.FileHome, "NotAPodcast"), 0764))
	require.NoError(t, os.Mkdir(filepath.Join(config.FileHome, "has-dashes"), 0764))

	require.NoError(t, MigrateFromFiles(config, db))

	var count int64
	require.NoError(t, db.Model(&Podcast{}).Count(&count).Error)
	assert.Equal(t, int64(0), count)
}

// ---------------------------------------------------------------------------
// RSS parsing
// ---------------------------------------------------------------------------

func TestParser_Parse(t *testing.T) {
	p, err := parsePodcastRss(testData, "https://test123")
	assert.NoError(t, err)
	assert.Equal(t, "Dan Carlin's Hardcore History", p.Name)
	assert.Equal(t, "c81d442464cc19295f94a97e95d762c3", p.Id)
	assert.Equal(t, 2, len(p.episodesMap))
	ep := p.episodesMap["6e50678087dc4fc44ad8f23e4d30de94"]
	require.NotNil(t, ep)
	assert.Equal(t, "Show 67 - Supernova in the East VI", ep.Name)
	assert.Equal(t, int64(250137274), ep.Length)
	assert.Equal(t, int64(1623165635), ep.PublishTimestamp)
}

func TestSyncNewData(t *testing.T) {
	p, _ := parsePodcastRss(testData, "https://test123")

	err := p.syncNewData(testDataWithUpdate)

	assert.Nil(t, err)
	assert.Equal(t, 3, len(p.episodesMap))
	assert.Equal(t, 3, len(p.Episodes))
}

func TestSyncNewData_ExistingLocalAudioPreserved(t *testing.T) {
	p, _ := parsePodcastRss(testData, "https://test123")

	// Simulate a locally-downloaded episode.
	ep := p.episodesMap["6e50678087dc4fc44ad8f23e4d30de94"]
	ep.AudioFile = "6e50678087dc4fc44ad8f23e4d30de94.mp3"

	require.NoError(t, p.syncNewData(testDataWithUpdate))

	// Local path must not be overwritten by the remote URL.
	assert.Equal(t, "6e50678087dc4fc44ad8f23e4d30de94.mp3",
		p.episodesMap["6e50678087dc4fc44ad8f23e4d30de94"].AudioFile)
}

func TestSyncNewData_DisableAutoUpdate(t *testing.T) {
	p, _ := parsePodcastRss(testData, "https://test123")
	p.Name = "My Custom Name"
	p.DisableAutoUpdate = true

	require.NoError(t, p.syncNewData(testDataWithUpdate))

	assert.Equal(t, "My Custom Name", p.Name)
	assert.Equal(t, 3, len(p.Episodes))
}

// ---------------------------------------------------------------------------
// RenderPodcasts
// ---------------------------------------------------------------------------

func TestRenderPodcasts(t *testing.T) {
	p, err := parsePodcastRss(testData, "https://test123")
	require.NoError(t, err)

	rss, err := RenderPodcasts([]Podcast{*p}, "http://localhost:8080")
	require.NoError(t, err)
	assert.Contains(t, rss, "<rss")
	assert.Contains(t, rss, "Show 67 - Supernova in the East VI")
	assert.Contains(t, rss, "http://localhost:8080/podcasts/")
}

func TestRenderPodcasts_Empty(t *testing.T) {
	rss, err := RenderPodcasts([]Podcast{}, "http://localhost:8080")
	require.NoError(t, err)
	assert.Contains(t, rss, "<rss")
}

// ---------------------------------------------------------------------------
// ResolveFeedURL
// ---------------------------------------------------------------------------

func TestResolveFeedURL_PassesThroughNonAppleURL(t *testing.T) {
	url, err := ResolveFeedURL("https://feeds.simplecast.com/Sl5CSM3S")
	require.NoError(t, err)
	assert.Equal(t, "https://feeds.simplecast.com/Sl5CSM3S", url)
}

func TestResolveFeedURL_ResolvesAppleURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "1200361736", r.URL.Query().Get("id"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"resultCount":1,"results":[{"feedUrl":"https://feeds.simplecast.com/Sl5CSM3S"}]}`))
	}))
	defer server.Close()

	originalBaseURL := itunesLookupBaseURL
	itunesLookupBaseURL = server.URL
	defer func() { itunesLookupBaseURL = originalBaseURL }()

	url, err := ResolveFeedURL("https://podcasts.apple.com/us/podcast/the-daily/id1200361736")
	require.NoError(t, err)
	assert.Equal(t, "https://feeds.simplecast.com/Sl5CSM3S", url)
}

func TestResolveFeedURL_NoResultsReturnsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"resultCount":0,"results":[]}`))
	}))
	defer server.Close()

	originalBaseURL := itunesLookupBaseURL
	itunesLookupBaseURL = server.URL
	defer func() { itunesLookupBaseURL = originalBaseURL }()

	_, err := ResolveFeedURL("https://podcasts.apple.com/us/podcast/does-not-exist/id999999")
	assert.Error(t, err)
}

// ---------------------------------------------------------------------------
// Test fixtures (RSS data)
// ---------------------------------------------------------------------------

const testData = `
<?xml version="1.0" encoding="UTF-8"?>
<?xml-stylesheet type="text/xsl" media="screen" href="/~d/styles/rss2enclosuresfull.xsl"?><?xml-stylesheet type="text/css" media="screen" href="http://feeds.feedburner.com/~d/styles/itemcontent.css"?><rss xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:media="http://search.yahoo.com/mrss/" xmlns:atom="http://www.w3.org/2005/Atom" version="2.0">
<channel>
      <title>Dan Carlin's Hardcore History</title>
       <description>In "Hardcore History" journalist and broadcaster Dan Carlin takes his "Martian", unorthodox way of thinking and applies it to the past. Was Alexander the Great as bad a person as Adolf Hitler? What would Apaches with modern weapons be like? Will our modern civilization ever fall like civilizations from past eras? This isn't academic history (and Carlin isn't a historian) but the podcast's unique blend of high drama, masterful narration and Twilight Zone-style twists has entertained millions of listeners.</description>
       <link>http://www.dancarlin.com</link>
                  <pubDate>Tue, 8 Jun 2021 15:20:35 PST</pubDate>
                  <language>en-us</language>
                                   <itunes:image href="http://www.dancarlin.com/graphics/DC_HH_iTunes.jpg" />
                                   <image><url>http://www.dancarlin.com/graphics/DC_HH_iTunes.jpg</url>
                                   <link>http://www.dancarlin.com</link><title>Dan Carlin's Hardcore History</title></image>
                              <itunes:keywords>History, Military, War, Ancient, Archaeology, Classics, Carlin</itunes:keywords>
                              <itunes:category text="History" />
                              <itunes:explicit>no</itunes:explicit>
<atom10:link xmlns:atom10="http://www.w3.org/2005/Atom" rel="self" type="application/rss+xml" href="http://feeds.feedburner.com/dancarlin/history" /><feedburner:info xmlns:feedburner="http://rssnamespace.org/feedburner/ext/1.0" uri="dancarlin/history" /><atom10:link xmlns:atom10="http://www.w3.org/2005/Atom" rel="hub" href="http://pubsubhubbub.appspot.com/" /><item>
<title>Show 67 - Supernova in the East VI</title>
<guid>http://traffic.libsyn.com/dancarlinhh/dchha67_Supernova_in_the_East_VI.mp3</guid>
<description>When do spirit, tenacity, resilience and bravery cross into madness? When cities are incinerated? When suicide attacks become the norm? When atomic weapons are used? Japan's leaders test the limits of national endurance in the war's last year.</description>
<pubDate>Tue, 8 Jun 2021 15:20:35 PST</pubDate>
<enclosure url="http://dts.podtrac.com/redirect.mp3/traffic.libsyn.com/dancarlinhh/dchha67_Supernova_in_the_East_VI.mp3" length="250137274" type="audio/mpeg" />
</item>
<item>
<title>Show 66 - Supernova in the East V</title>
<guid>http://traffic.libsyn.com/dancarlinhh/dchha66_Supernova_in_the_East_V.mp3</guid>
<description>Can suicidal bravery and fanatical determination make up for material, industrial and numerical insufficiency? As the Asia-Pacific conflict turns against the Japanese these questions are put to the test. The results are nightmarish.</description>
<pubDate>Fri, 13 Nov 2020 17:08:26 PST</pubDate>
<enclosure url="http://dts.podtrac.com/redirect.mp3/traffic.libsyn.com/dancarlinhh/dchha66_Supernova_in_the_East_V.mp3" length="154515612" type="audio/mpeg" />
</item>
</channel>
</rss>
`

const testDataWithUpdate = `
<?xml version="1.0" encoding="UTF-8"?>
<?xml-stylesheet type="text/xsl" media="screen" href="/~d/styles/rss2enclosuresfull.xsl"?><?xml-stylesheet type="text/css" media="screen" href="http://feeds.feedburner.com/~d/styles/itemcontent.css"?><rss xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:media="http://search.yahoo.com/mrss/" xmlns:atom="http://www.w3.org/2005/Atom" version="2.0">
<channel>
      <title>Dan Carlin's Hardcore History</title>
       <description>In "Hardcore History" journalist and broadcaster Dan Carlin takes his "Martian", unorthodox way of thinking and applies it to the past. Was Alexander the Great as bad a person as Adolf Hitler? What would Apaches with modern weapons be like? Will our modern civilization ever fall like civilizations from past eras? This isn't academic history (and Carlin isn't a historian) but the podcast's unique blend of high drama, masterful narration and Twilight Zone-style twists has entertained millions of listeners.</description>
       <link>http://www.dancarlin.com</link>
                  <pubDate>Tue, 8 Jun 2021 15:20:35 PST</pubDate>
                  <language>en-us</language>
                                   <itunes:image href="http://www.dancarlin.com/graphics/DC_HH_iTunes.jpg" />
                                   <image><url>http://www.dancarlin.com/graphics/DC_HH_iTunes.jpg</url>
                                   <link>http://www.dancarlin.com</link><title>Dan Carlin's Hardcore History</title></image>
                              <itunes:keywords>History, Military, War, Ancient, Archaeology, Classics, Carlin</itunes:keywords>
                              <itunes:category text="History" />
                              <itunes:explicit>no</itunes:explicit>
<atom10:link xmlns:atom10="http://www.w3.org/2005/Atom" rel="self" type="application/rss+xml" href="http://feeds.feedburner.com/dancarlin/history" /><feedburner:info xmlns:feedburner="http://rssnamespace.org/feedburner/ext/1.0" uri="dancarlin/history" /><atom10:link xmlns:atom10="http://www.w3.org/2005/Atom" rel="hub" href="http://pubsubhubbub.appspot.com/" /><item>
<title>Show 67 - Supernova in the East VI</title>
<guid>http://traffic.libsyn.com/dancarlinhh/dchha67_Supernova_in_the_East_VI.mp3</guid>
<description>When do spirit, tenacity, resilience and bravery cross into madness? When cities are incinerated? When suicide attacks become the norm? When atomic weapons are used? Japan's leaders test the limits of national endurance in the war's last year.</description>
<pubDate>Tue, 8 Jun 2021 15:20:35 PST</pubDate>
<enclosure url="http://dts.podtrac.com/redirect.mp3/traffic.libsyn.com/dancarlinhh/dchha67_Supernova_in_the_East_VI.mp3" length="250137274" type="audio/mpeg" />
</item>
<item>
<title>Show 66 - Supernova in the East V</title>
<guid>http://traffic.libsyn.com/dancarlinhh/dchha66_Supernova_in_the_East_V.mp3</guid>
<description>Can suicidal bravery and fanatical determination make up for material, industrial and numerical insufficiency? As the Asia-Pacific conflict turns against the Japanese these questions are put to the test. The results are nightmarish.</description>
<pubDate>Fri, 13 Nov 2020 17:08:26 PST</pubDate>
<enclosure url="http://dts.podtrac.com/redirect.mp3/traffic.libsyn.com/dancarlinhh/dchha66_Supernova_in_the_East_V.mp3" length="154515612" type="audio/mpeg" />
</item>
<item>
<title>Show 65 - Supernova in the East IV</title>
<guid>http://traffic.libsyn.com/dancarlinhh/dchha65_Supernova_in_the_East_IV.mp3</guid>
<description>Coral Sea, Midway and Guadalcanal are three of the most famous battles of the Second World War. Together they will shift the momentum in the Pacific theater and usher in the era of modern naval and amphibious warfare.</description>
<pubDate>Wed, 3 Jun 2020 15:20:44 PST</pubDate>
<enclosure url="http://dts.podtrac.com/redirect.mp3/traffic.libsyn.com/dancarlinhh/dchha65_Supernova_in_the_East_IV.mp3" length="174313810" type="audio/mpeg" />
</item>
</channel>
</rss>
`
