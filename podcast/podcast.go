package podcast

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/feeds"
	"github.com/hajimehoshi/go-mp3"
	"github.com/mmcdole/gofeed"
	"gorm.io/gorm"
	"k8s.io/klog/v2"
)

const podcastImageFilenameNoExt = "image"

// browserUserAgent mimics a common desktop browser. Some CDNs (e.g. Acast's
// sphinx.acast.com) return HTTP 403 for Go's default "Go-http-client" User-Agent,
// so feed, image, and episode downloads must send a browser-like UA instead.
const browserUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"

// httpGetWithUA performs an HTTP GET with a browser-like User-Agent set, since
// some podcast CDNs reject requests carrying Go's default User-Agent header.
func httpGetWithUA(url string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", browserUserAgent)
	return http.DefaultClient.Do(req)
}

// ValidateAudioFile reads the first 512 bytes of a file and returns an error
// if the detected content type is text-based (i.e. an HTML/JSON error page
// was saved instead of audio data).
func ValidateAudioFile(filePath string) error {
	f, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer f.Close()

	buf := make([]byte, 512)
	n, err := f.Read(buf)
	if err != nil {
		return fmt.Errorf("read header: %w", err)
	}

	contentType := http.DetectContentType(buf[:n])
	if strings.HasPrefix(contentType, "text/") {
		return fmt.Errorf("file content type is %q, expected audio", contentType)
	}

	return nil
}

type Episode struct {
	PodcastID        string `json:"-" gorm:"primaryKey;index:idx_episodes_podcast_publish,priority:1"`
	Id               string `json:"id" gorm:"primaryKey"`
	Name             string `json:"name"`
	Description      string `json:"description"`
	AudioFile        string `json:"audio_file"`
	RSSAudioURL      string `json:"rss_audio_url"`
	Length           int64  `json:"audio_length_sec"`
	ReadOrder        int    `json:"read_order"`
	PublishTimestamp int64  `json:"publish_timestamp" gorm:"index:idx_episodes_podcast_publish,priority:2"`
}

type Podcast struct {
	Id                string `json:"id" gorm:"primaryKey"`
	Name              string `json:"name"`
	Description       string `json:"description"`
	ImageFile         string `json:"image_file"`
	episodesMap       map[string]*Episode
	Episodes          []*Episode `json:"episodes,omitempty" gorm:"foreignKey:PodcastID;references:Id"`
	RSSUrl            string     `json:"rss_url"`
	DisableAutoUpdate bool       `json:"disable_auto_update,omitempty"`
	LatestEpisode     *Episode   `json:"latest_episode" gorm:"-"`

	// preExistingEpisodeIDs records, as of the start of syncNewData, which
	// episode IDs were already known (as opposed to newly discovered in this
	// RSS sync). Update uses it to avoid blindly overwriting the download
	// pipeline's own fields (AudioFile/RSSAudioURL/Length) for episodes that
	// already existed - see episodeFeedSyncColumns' doc comment for why.
	preExistingEpisodeIDs map[string]struct{}

	// feedChangedEpisodeIDs records which pre-existing episodes syncNewData
	// actually changed (today only ReadOrder can change for an existing
	// episode). When non-nil, saveEpisodesFromFeed skips writing existing
	// episodes not in this set - otherwise every sync would UPDATE every
	// episode row of every podcast even when the feed hasn't changed.
	feedChangedEpisodeIDs map[string]struct{}
}

type Config struct {
	FileHome string `json:"file_home"`
}

type PodcastWatcher struct {
	podcastsToUpdate     chan Podcast
	currentDownloads     map[string]int
	currentDownloadsLock sync.RWMutex
	config               Config
	db                   *gorm.DB
}

const threads = 5

func NewPodcastWatcher(config Config, db *gorm.DB) PodcastWatcher {
	return PodcastWatcher{
		podcastsToUpdate:     make(chan Podcast, 500),
		currentDownloads:     make(map[string]int),
		currentDownloadsLock: sync.RWMutex{},
		config:               config,
		db:                   db,
	}
}

// RegisterUpdating returns if podcast is already updating
func (pw *PodcastWatcher) RegisterUpdating(podcast Podcast, threadIdx int) bool {
	pw.currentDownloadsLock.Lock()
	defer pw.currentDownloadsLock.Unlock()

	if _, ok := pw.currentDownloads[podcast.Id]; ok {
		return true
	} else {
		pw.currentDownloads[podcast.Id] = threadIdx
		return false
	}
}

func (pw *PodcastWatcher) UnRegisterUpdating(podcast Podcast) {
	pw.currentDownloadsLock.Lock()
	defer pw.currentDownloadsLock.Unlock()

	delete(pw.currentDownloads, podcast.Id)
}

func (pw *PodcastWatcher) Run(config Config) {

	for i := 0; i < threads; i++ {
		go func() {
			for podcastToUpdate := range pw.podcastsToUpdate {
				func() {
					isAlreadyUpdating := pw.RegisterUpdating(podcastToUpdate, i)
					defer pw.UnRegisterUpdating(podcastToUpdate)

					if isAlreadyUpdating {
						klog.Infof("already updating podcast (%s), skipping", podcastToUpdate.Name)
						return
					}
					// Always sync from a fresh DB load rather than whatever
					// snapshot was enqueued: callers enqueue metadata-only
					// rows, and a private copy means Update's in-place
					// episode mutations can't race with anything else.
					fresh, err := pw.loadPodcastForUpdate(podcastToUpdate.Id)
					if err != nil {
						klog.Errorf("error loading podcast (%s) for update: %s", podcastToUpdate.Name, err)
						return
					}
					if err := fresh.Update(config, pw.db); err != nil {
						klog.Errorf("error updating podcast (%s): %s", podcastToUpdate.Name, err)
					}
				}()
			}
		}()
	}
}

func (pw *PodcastWatcher) Stop() {
	close(pw.podcastsToUpdate)
}

func (pw *PodcastWatcher) QueueEmpty() bool {
	return len(pw.podcastsToUpdate) == 0
}

// RequeueEpisodeDownload resets the episode's local AudioFile back to its
// original RSS URL and re-enqueues the podcast for download.
func (pw *PodcastWatcher) RequeueEpisodeDownload(podcastID, episodeID string) error {
	var ep Episode
	if err := pw.db.Where("podcast_id = ? AND id = ?", podcastID, episodeID).First(&ep).Error; err != nil {
		return fmt.Errorf("episode %s not found: %w", episodeID, err)
	}

	if ep.RSSAudioURL == "" {
		return fmt.Errorf("episode %s has no RSS audio URL stored, cannot requeue", episodeID)
	}

	ep.AudioFile = ep.RSSAudioURL
	ep.Length = 0
	if err := pw.db.Save(&ep).Error; err != nil {
		return fmt.Errorf("reset episode %s audio file: %w", episodeID, err)
	}

	p, err := pw.GetPodcastMetadata(podcastID)
	if err != nil {
		return fmt.Errorf("get podcast %s for requeue: %w", podcastID, err)
	}

	klog.Infof("requeuing episode %q of podcast %q for re-download", ep.Name, p.Name)
	pw.EnqueuePodcast(*p)
	return nil
}

func (pw *PodcastWatcher) EnqueuePodcast(podcast Podcast) {
	klog.Infof("enqueued podcast %s for update", podcast.Name)
	pw.podcastsToUpdate <- podcast
}

// GetPodcast loads a podcast with its *entire* episode list, sorted
// newest-first. This is expensive for podcasts with thousands of episodes -
// request handlers should use GetPodcastMetadata / ListEpisodesPage /
// GetEpisode instead.
func (pw *PodcastWatcher) GetPodcast(id string) (*Podcast, error) {
	podcast, err := pw.loadPodcastForUpdate(id)
	if err != nil {
		return nil, err
	}

	sortEpisodesNewestFirst(podcast.Episodes)

	if len(podcast.Episodes) <= 0 {
		return nil, fmt.Errorf("podcast with 0 episodes")
	}
	podcast.LatestEpisode = podcast.Episodes[0]

	return podcast, nil
}

// loadPodcastForUpdate loads a podcast with its full episode list and
// episodesMap populated - the starting state Update/syncNewData expect.
// Unlike GetPodcast it accepts podcasts with zero episodes, so a feed that
// is temporarily empty still gets re-synced.
func (pw *PodcastWatcher) loadPodcastForUpdate(id string) (*Podcast, error) {
	podcast := NewPodcastObj()
	if err := pw.db.Preload("Episodes").Where("id = ?", id).First(&podcast).Error; err != nil {
		return nil, err
	}
	podcast.fillEpisodeMap()
	return &podcast, nil
}

// sortEpisodesNewestFirst orders episodes by publish date, then feed read
// order - the same ordering ListEpisodesPage applies in SQL.
func sortEpisodesNewestFirst(episodes []*Episode) {
	sort.SliceStable(episodes, func(i, j int) bool {
		if episodes[i].PublishTimestamp == episodes[j].PublishTimestamp {
			return episodes[i].ReadOrder > episodes[j].ReadOrder
		}
		return episodes[i].PublishTimestamp > episodes[j].PublishTimestamp
	})
}

// GetPodcastMetadata fetches a single podcast row plus its latest episode,
// without loading the podcast's full episode list.
func (pw *PodcastWatcher) GetPodcastMetadata(id string) (*Podcast, error) {
	podcasts := make([]Podcast, 0, 1)
	if err := pw.db.Where("id = ?", id).Limit(1).Find(&podcasts).Error; err != nil {
		return nil, err
	}
	if len(podcasts) == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	if err := pw.attachLatestEpisodes(podcasts); err != nil {
		return nil, err
	}
	return &podcasts[0], nil
}

// attachLatestEpisodes sets LatestEpisode on each podcast with one query
// that reads only the newest episode per podcast (a backward index scan on
// idx_episodes_podcast_publish), never the full episode lists.
func (pw *PodcastWatcher) attachLatestEpisodes(podcasts []Podcast) error {
	if len(podcasts) == 0 {
		return nil
	}
	ids := make([]string, len(podcasts))
	for i := range podcasts {
		ids[i] = podcasts[i].Id
	}

	var latest []*Episode
	err := pw.db.Raw(`
		SELECT e.* FROM podcasts p
		CROSS JOIN LATERAL (
			SELECT * FROM episodes
			WHERE episodes.podcast_id = p.id
			ORDER BY publish_timestamp DESC, read_order DESC
			LIMIT 1
		) e
		WHERE p.id IN ?`, ids).Scan(&latest).Error
	if err != nil {
		return err
	}

	byPodcast := make(map[string]*Episode, len(latest))
	for _, ep := range latest {
		byPodcast[ep.PodcastID] = ep
	}
	for i := range podcasts {
		podcasts[i].LatestEpisode = byPodcast[podcasts[i].Id]
	}
	return nil
}

// DefaultEpisodePageSize and MaxEpisodePageSize bound the page_size accepted
// by ListEpisodesPage (and the /podcasts/{id}/episodes handler built on top
// of it), so a client can't force an unbounded-size query against a podcast
// with thousands of episodes.
const (
	DefaultEpisodePageSize = 20
	MaxEpisodePageSize     = 100
)

// GetEpisode fetches a single episode by its (podcast ID, episode ID) key,
// without loading the podcast's full episode list. This backs the
// /podcasts/{id}/episodes/{id} endpoint, used by the player page to resolve
// a deep-linked episode cheaply.
func (pw *PodcastWatcher) GetEpisode(podcastID, episodeID string) (*Episode, error) {
	var ep Episode
	result := pw.db.Where("podcast_id = ? AND id = ?", podcastID, episodeID).First(&ep)
	if result.Error != nil {
		return nil, result.Error
	}
	return &ep, nil
}

// ListEpisodesPage returns a single page of a podcast's episodes, sorted
// newest-first (matching GetPodcast/sortEpisodesNewestFirst's
// ordering), along with the total episode count for that podcast. Unlike
// GetPodcast, this queries the database directly (ordering/pagination done
// in SQL) rather than loading every episode into memory, since some
// podcasts have thousands of episodes.
func (pw *PodcastWatcher) ListEpisodesPage(podcastID string, page, pageSize int) ([]*Episode, int64, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = DefaultEpisodePageSize
	}
	if pageSize > MaxEpisodePageSize {
		pageSize = MaxEpisodePageSize
	}

	var total int64
	if err := pw.db.Model(&Episode{}).Where("podcast_id = ?", podcastID).Count(&total).Error; err != nil {
		return nil, 0, err
	}

	var episodes []*Episode
	result := pw.db.Where("podcast_id = ?", podcastID).
		Order("publish_timestamp desc, read_order desc").
		Limit(pageSize).
		Offset((page - 1) * pageSize).
		Find(&episodes)
	if result.Error != nil {
		return nil, 0, result.Error
	}

	return episodes, total, nil
}

// ListPodcastsPage returns one page of podcasts (metadata + LatestEpisode,
// no episode lists), ordered newest-episode-first with episode-less
// podcasts last, plus the total podcast count. Ordering and pagination are
// done in SQL, so this never loads full episode lists.
func (pw *PodcastWatcher) ListPodcastsPage(page, pageSize int) ([]Podcast, int64, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 1
	}

	var total int64
	if err := pw.db.Model(&Podcast{}).Count(&total).Error; err != nil {
		return nil, 0, err
	}

	podcasts := make([]Podcast, 0, pageSize)
	err := pw.db.Raw(`
		SELECT p.* FROM podcasts p
		LEFT JOIN LATERAL (
			SELECT max(publish_timestamp) AS latest
			FROM episodes WHERE episodes.podcast_id = p.id
		) l ON true
		ORDER BY l.latest DESC NULLS LAST, p.id
		LIMIT ? OFFSET ?`, pageSize, (page-1)*pageSize).Scan(&podcasts).Error
	if err != nil {
		return nil, 0, err
	}

	if err := pw.attachLatestEpisodes(podcasts); err != nil {
		return nil, 0, err
	}
	return podcasts, total, nil
}

// ListPodcastRows returns every podcast's metadata row (no episodes, no
// LatestEpisode) - enough to enqueue them for an RSS sync, since the update
// worker reloads each podcast's episodes itself (see Run).
func (pw *PodcastWatcher) ListPodcastRows() ([]Podcast, error) {
	var podcasts []Podcast
	if err := pw.db.Order("id").Find(&podcasts).Error; err != nil {
		return nil, err
	}
	return podcasts, nil
}

// ListPodcastsWithEpisodes loads every podcast with its full episode list
// (each sorted newest-first), podcasts ordered newest-episode-first. This
// reads every episode row and is only meant for the aggregate RSS feed.
func (pw *PodcastWatcher) ListPodcastsWithEpisodes() ([]Podcast, error) {
	var podcasts []Podcast
	if err := pw.db.Preload("Episodes").Find(&podcasts).Error; err != nil {
		return nil, err
	}

	for idx := range podcasts {
		sortEpisodesNewestFirst(podcasts[idx].Episodes)
		if len(podcasts[idx].Episodes) > 0 {
			podcasts[idx].LatestEpisode = podcasts[idx].Episodes[0]
		}
	}

	sort.SliceStable(podcasts, func(i, j int) bool {
		li, lj := podcasts[i].LatestEpisode, podcasts[j].LatestEpisode
		if li == nil || lj == nil {
			return li != nil && lj == nil
		}
		return li.PublishTimestamp > lj.PublishTimestamp
	})

	return podcasts, nil
}

func NewPodcastObj() Podcast {
	return Podcast{
		episodesMap: make(map[string]*Episode),
	}
}

func (p *Podcast) readCurrentFeed() (string, error) {
	resp, err := httpGetWithUA(p.RSSUrl)
	if err != nil {
		return "", fmt.Errorf("error making get request %s: %s", p.RSSUrl, err)
	}

	body, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	return string(body), nil
}

func makeId(name string) string {
	hash := md5.Sum([]byte(name))
	return hex.EncodeToString(hash[:])
}

func RenderPodcasts(podcasts []Podcast, hostPrefix string) (string, error) {
	var items []*feeds.Item

	for _, podcast := range podcasts {
		for _, ep := range podcast.Episodes {
			streamURL := hostPrefix + "/podcasts/" + podcast.Id + "/episodes/" + ep.Id + "/stream"
			items = append(items, &feeds.Item{
				Title: podcast.Name + " - " + ep.Name,
				Link:  &feeds.Link{Href: streamURL},
				Enclosure: &feeds.Enclosure{
					Url:  streamURL,
					Type: "audio",
				},
				Description: ep.Description,
				Id:          podcast.Id + "--" + ep.Id,
				Updated:     time.Unix(ep.PublishTimestamp, 0),
				Created:     time.Unix(ep.PublishTimestamp, 0),
			})
		}
	}

	feed := feeds.Feed{
		Title: "Local Podcasts",
		Link: &feeds.Link{
			Href: "https://github.com/nathanamorin/local-podcasts",
		},
		Description: "Local Podcasts Consolidated Feed",
		Updated:     time.Now(),
		Created:     time.Now(),
		Items:       items,
	}

	return feed.ToRss()
}

func parsePodcastRss(feedData string, rssUrl string) (*Podcast, error) {
	fp := gofeed.NewParser()
	feed, err := fp.ParseString(feedData)

	if err != nil {
		return nil, err
	}
	episodes := make([]*Episode, 0)
	for i, item := range feed.Items {
		if len(item.Enclosures) <= 0 {
			continue
		}
		audio := item.Enclosures[0]

		id := makeId(item.Title)

		publishedTime := item.PublishedParsed
		if publishedTime == nil {
			currentTime := time.Now()
			publishedTime = &currentTime
		}

		audioLength, err := strconv.ParseInt(audio.Length, 10, 64)
		if err != nil {
			audioLength = 0
			klog.Infof("invalid audio length %s for podcast %s", audio.Length, feed.Title)
		}

		episodes = append(episodes, &Episode{
			Name:             item.Title,
			Id:               id,
			Description:      item.Description,
			AudioFile:        audio.URL,
			RSSAudioURL:      audio.URL,
			ReadOrder:        i,
			PublishTimestamp: publishedTime.Unix(),
			Length:           audioLength,
		})
	}

	image := feed.Image
	var imageUrl string
	if image != nil {
		imageUrl = image.URL
	} else {
		imageUrl = "static/default_image.jpg"
	}
	podcast := Podcast{
		Name:        feed.Title,
		Id:          makeId(feed.Title),
		episodesMap: make(map[string]*Episode),
		Description: feed.Description,
		Episodes:    episodes,
		ImageFile:   imageUrl,
		RSSUrl:      rssUrl,
	}

	podcast.fillEpisodeMap()

	return &podcast, nil

}

func (p *Podcast) GetImage(config Config) string {
	return filepath.Join(config.FileHome, p.Id, p.ImageFile)
}

func (p *Podcast) GetAudioFile(config Config, episodeId string) (string, error) {
	episode, ok := p.episodesMap[episodeId]
	if !ok {
		return "", fmt.Errorf("episode id (%s) not found", episodeId)
	}
	filePath := filepath.Join(config.FileHome, p.Id, episode.AudioFile)
	if _, err := os.Stat(filePath); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return "", err
		}
	}

	return filePath, nil
}

// GetEpisodeAudioFilePath resolves an episode's on-disk audio path via a
// single-row query, instead of going through PodcastWatcher.GetPodcast
// (which Preloads every episode of the podcast). It's used on the hot path
// serving episode streams to worker fingerprinting requests, where
// Preloading an entire podcast's episode list for a one-row lookup would be
// needlessly wasteful under high worker concurrency.
func GetEpisodeAudioFilePath(db *gorm.DB, config Config, podcastID, episodeID string) (string, error) {
	var episode Episode
	if err := db.Where("podcast_id = ? AND id = ?", podcastID, episodeID).First(&episode).Error; err != nil {
		return "", fmt.Errorf("episode id (%s) not found: %w", episodeID, err)
	}
	return filepath.Join(config.FileHome, podcastID, episode.AudioFile), nil
}

func (p *Podcast) mergeNewInfo(newPodcast *Podcast) {
	p.Name = newPodcast.Name
	p.ImageFile = newPodcast.ImageFile
	p.Description = newPodcast.Description
}

func AddPodcast(config Config, db *gorm.DB, RSSUrl string) (*Podcast, error) {
	feedURL, err := ResolveFeedURL(RSSUrl)
	if err != nil {
		return nil, err
	}

	podcast := NewPodcastObj()
	podcast.RSSUrl = feedURL
	feedData, err := podcast.readCurrentFeed()
	if err != nil {
		return nil, err
	}

	newPodcastInfo, err := parsePodcastRss(feedData, podcast.RSSUrl)
	if err != nil {
		return nil, fmt.Errorf("error parsing podcast rss: %s", err)
	}

	if err = newPodcastInfo.SavePodcastMetadata(config, db); err != nil {
		return nil, err
	}

	return newPodcastInfo, nil
}

// applePodcastsURLRegex matches podcasts.apple.com URLs and captures the
// numeric podcast ("collection") ID, e.g.
// https://podcasts.apple.com/us/podcast/the-daily/id1200361736 -> 1200361736.
var applePodcastsURLRegex = regexp.MustCompile(`^https?://(?:[a-z0-9-]+\.)?podcasts\.apple\.com/.*[/?]id(\d+)`)

// itunesLookupResponse models the subset of the iTunes Lookup API response
// (https://itunes.apple.com/lookup?id=<id>) that's needed to resolve a
// podcast's RSS feed URL.
type itunesLookupResponse struct {
	ResultCount int `json:"resultCount"`
	Results     []struct {
		FeedURL string `json:"feedUrl"`
	} `json:"results"`
}

// itunesLookupBaseURL is the iTunes Lookup API endpoint, overridable in
// tests to point at a mock server.
var itunesLookupBaseURL = "https://itunes.apple.com/lookup"

// ResolveFeedURL accepts either a direct RSS feed URL or an Apple Podcasts
// show URL (e.g. https://podcasts.apple.com/us/podcast/the-daily/id1200361736)
// and returns the underlying RSS feed URL. Apple Podcasts URLs are resolved
// via Apple's free, public iTunes Lookup API. Any other URL is returned
// unchanged.
func ResolveFeedURL(url string) (string, error) {
	matches := applePodcastsURLRegex.FindStringSubmatch(url)
	if matches == nil {
		return url, nil
	}
	podcastID := matches[1]

	lookupURL := fmt.Sprintf("%s?id=%s&entity=podcast", itunesLookupBaseURL, podcastID)
	resp, err := httpGetWithUA(lookupURL)
	if err != nil {
		return "", fmt.Errorf("resolving Apple Podcasts URL %q: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("resolving Apple Podcasts URL %q: unexpected HTTP %d from iTunes lookup API", url, resp.StatusCode)
	}

	var lookup itunesLookupResponse
	if err := json.NewDecoder(resp.Body).Decode(&lookup); err != nil {
		return "", fmt.Errorf("resolving Apple Podcasts URL %q: decoding iTunes lookup response: %w", url, err)
	}

	if lookup.ResultCount == 0 || len(lookup.Results) == 0 || lookup.Results[0].FeedURL == "" {
		return "", fmt.Errorf("resolving Apple Podcasts URL %q: no RSS feed found for podcast id %s", url, podcastID)
	}

	klog.Infof("resolved Apple Podcasts URL %q to RSS feed %q", url, lookup.Results[0].FeedURL)
	return lookup.Results[0].FeedURL, nil
}

func (p *Podcast) checkPodcastDirExists(config Config) error {
	podcastDir := filepath.Join(config.FileHome, p.Id)
	if _, err := os.Stat(podcastDir); errors.Is(err, os.ErrNotExist) {
		err := os.Mkdir(podcastDir, 0764)
		if err != nil {
			return err
		}
	}

	return nil
}

func (p *Podcast) syncNewData(feedData string) error {

	currentNumPodcasts := len(p.Episodes)
	newPodcastInfo, err := parsePodcastRss(feedData, p.RSSUrl)

	if err != nil {
		return fmt.Errorf("error parsing podcast rss in update: %s", err)
	}

	if !p.DisableAutoUpdate {
		p.mergeNewInfo(newPodcastInfo)
	}

	if p.episodesMap == nil {
		p.episodesMap = make(map[string]*Episode)
	}

	p.preExistingEpisodeIDs = make(map[string]struct{}, len(p.episodesMap))
	for id := range p.episodesMap {
		p.preExistingEpisodeIDs[id] = struct{}{}
	}

	p.feedChangedEpisodeIDs = make(map[string]struct{})
	for id, ep := range newPodcastInfo.episodesMap {
		if existing, exists := p.episodesMap[id]; !exists {
			p.episodesMap[id] = ep
		} else if !p.DisableAutoUpdate && existing.ReadOrder != ep.ReadOrder {
			existing.ReadOrder = ep.ReadOrder
			p.feedChangedEpisodeIDs[id] = struct{}{}
		}
	}

	p.Episodes = make([]*Episode, 0)

	for _, v := range p.episodesMap {
		p.Episodes = append(p.Episodes, v)
	}

	newNumPodcasts := len(p.Episodes)

	klog.Infof("discovered %d new episodes of podcast %s", newNumPodcasts-currentNumPodcasts, p.Name)

	return nil
}

func (p *Podcast) Update(config Config, db *gorm.DB) error {

	klog.Infof("updating podcast: %s", p.Name)

	feedData, err := p.readCurrentFeed()
	if err != nil {
		return fmt.Errorf("error reading podcast rss in update: %s", err)
	}

	err = p.syncNewData(feedData)
	if err != nil {
		return fmt.Errorf("error syncing new data into existing podcast data: %s", err)
	}

	if err := p.checkPodcastDirExists(config); err != nil {
		return err
	}

	// Persist podcast + new/changed episode metadata immediately (remote
	// URLs) so the podcast is queryable before any audio files finish
	// downloading. This is the only place episodes are written during a
	// sync - the loop below just enqueues download jobs.
	if err = p.SavePodcastMetadata(config, db); err != nil {
		return fmt.Errorf("error saving metadata before episode sync: %s", err)
	}

	const episodeThreads = 5
	sem := make(chan struct{}, episodeThreads)
	var wg sync.WaitGroup

	for _, ep := range p.Episodes {
		wg.Add(1)
		sem <- struct{}{}
		go func(ep *Episode) {
			defer wg.Done()
			defer func() { <-sem }()

			if err := p.SyncPodcastEpisode(db, ep); err != nil {
				klog.Errorf("error syncing episode %s: %s", ep.Name, err)
			}
		}(ep)
	}

	wg.Wait()
	return nil
}

// GetAudioLength computes audioFile's duration in seconds. MP4-family files
// (m4a/mp4/m4b) are read from their movie header; anything else is decoded
// as mp3. It's a pure, DB-free function so worker pods (which
// have no database access) can call it directly after downloading a file.
func GetAudioLength(audioFile string) (int64, error) {
	info, err := os.Stat(audioFile)
	if err != nil {
		return -1, fmt.Errorf("stat %s: %w", audioFile, err)
	}
	if info.Size() == 0 {
		return -1, fmt.Errorf("audio file is empty: %s", audioFile)
	}

	r, err := os.Open(audioFile)
	if err != nil {
		return -1, fmt.Errorf("open %s: %w", audioFile, err)
	}
	defer r.Close()

	header := make([]byte, 12)
	if _, err := io.ReadFull(r, header); err == nil && isMP4(header) {
		length, err := mp4Duration(r, info.Size())
		if err != nil {
			return -1, fmt.Errorf("read mp4 duration %s (size=%d): %w", audioFile, info.Size(), err)
		}
		return length, nil
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return -1, fmt.Errorf("seek %s: %w", audioFile, err)
	}

	d, err := mp3.NewDecoder(r)
	if err != nil {
		return -1, fmt.Errorf("decode mp3 %s (size=%d): %w", audioFile, info.Size(), err)
	}

	const sampleSize = int64(4)
	samples := d.Length() / sampleSize
	return samples / int64(d.SampleRate()), nil
}

// EpisodeAudioFilename derives the local filename an episode's audio will be
// saved under, from its remote URL and episode ID. Both the main app (when
// building a download job's destination path) and worker pods (which must
// agree on the same filename) use this.
func EpisodeAudioFilename(episodeID, remoteURL string) string {
	ext := filepath.Ext(remoteURL)
	if ext == "" {
		ext = ".mp3"
	}
	ext = strings.Split(ext, "?")[0]
	return episodeID + ext
}

// DownloadAudioFile fetches url into destPath, validating that the response
// is actually audio (not an HTML/JSON error page saved by a flaky CDN). It's
// a pure, DB-free function so it can run unmodified inside worker pods, which
// have no database access and perform all downloading/fingerprinting work
// claimed from the main app's internal job API (see handlers/jobs.go).
func DownloadAudioFile(url, destPath string) (int64, error) {
	resp, err := httpGetWithUA(url)
	if err != nil {
		return 0, fmt.Errorf("GET %s: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("unexpected HTTP %d downloading %s", resp.StatusCode, url)
	}

	// Remove any existing (possibly partial) file before writing.
	if _, err := os.Stat(destPath); !errors.Is(err, os.ErrNotExist) {
		if err := os.Remove(destPath); err != nil {
			return 0, fmt.Errorf("remove existing file %s: %w", destPath, err)
		}
	}

	file, err := os.Create(destPath)
	if err != nil {
		return 0, fmt.Errorf("create %s: %w", destPath, err)
	}

	n, err := file.ReadFrom(resp.Body)
	file.Close()
	if err != nil {
		os.Remove(destPath)
		return 0, fmt.Errorf("write %s (wrote %d bytes): %w", destPath, n, err)
	}
	if n == 0 {
		os.Remove(destPath)
		return 0, fmt.Errorf("downloaded 0 bytes from %s", url)
	}

	if err := ValidateAudioFile(destPath); err != nil {
		os.Remove(destPath)
		return 0, fmt.Errorf("failed audio validation (likely error page): %w", err)
	}

	return n, nil
}

// SyncPodcastEpisode no longer downloads audio or computes length in-process
// — that work (CPU/IO heavy) is done by separate, horizontally-scalable
// worker pods. This just enqueues a download job the first time an episode
// with a remote (http) AudioFile is seen; once a worker completes it,
// podcast.CompleteJob updates the Episode row directly (AudioFile/Length)
// and chains a fingerprint job.
func (p *Podcast) SyncPodcastEpisode(db *gorm.DB, episode *Episode) error {
	if strings.HasPrefix(episode.AudioFile, "http") {
		if err := EnqueueDownloadJob(db, p.Id, episode.Id, episode.PublishTimestamp); err != nil {
			return fmt.Errorf("enqueue download job for episode %q: %w", episode.Name, err)
		}
	}
	return nil
}

func (p *Podcast) SavePodcastMetadata(config Config, db *gorm.DB) error {

	if err := p.checkPodcastDirExists(config); err != nil {
		return err
	}

	if !p.DisableAutoUpdate {
		if strings.HasPrefix(p.ImageFile, "http") {
			resp, err := httpGetWithUA(p.ImageFile)
			if err != nil {
				return err
			}
			imageData, err := ioutil.ReadAll(resp.Body)
			if err != nil {
				return err
			}

			imageFileName := podcastImageFilenameNoExt + filepath.Ext(p.ImageFile)
			err = ioutil.WriteFile(
				filepath.Join(config.FileHome, p.Id, imageFileName),
				imageData, 0764)

			if err != nil {
				return err
			}

			p.ImageFile = imageFileName
		}
	}

	// Ensure all episodes have the correct PodcastID set before saving.
	for _, ep := range p.Episodes {
		ep.PodcastID = p.Id
	}

	// Explicitly save the Podcast row before its Episodes, in their own
	// statements inside one transaction, rather than relying on GORM's
	// FullSaveAssociations to order this automatically: when Save() takes
	// the update path (p.Id already set, as it always is here), GORM saves
	// hasMany associations *before* updating the main record - under
	// SQLite this went unnoticed because its foreign key enforcement is
	// off by default, but PostgreSQL enforces the episodes->podcasts FK on
	// every statement, so inserting/upserting an episode before its parent
	// podcast row exists fails immediately.
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Omit("Episodes").Save(p).Error; err != nil {
			return err
		}
		if len(p.Episodes) == 0 {
			return nil
		}
		return p.saveEpisodesFromFeed(tx)
	})
}

// episodeFeedSyncColumns are the only episode columns an RSS-feed sync is
// ever allowed to overwrite for an episode that already existed before this
// sync cycle began. AudioFile/RSSAudioURL/Length are owned by the download
// job pipeline (podcast/job.go's ClaimJob/CompleteJob and
// PodcastWatcher.RequeueEpisodeDownload) — a Podcast snapshot taken at the
// start of a (possibly slow, RSS-fetch-bound) Update() call can go stale
// relative to a concurrent download completing or a requeue resetting
// AudioFile back to a URL; blindly re-saving the whole stale in-memory
// Episode row would silently revert that concurrent change, leaving the
// episode permanently unplayable (the DB says "downloaded" with a stale
// filename/URL that no longer matches reality, and nothing else will ever
// retry it). New episodes (first seen in this sync) have no such concurrent
// writer yet, so they're always safe to insert in full.
var episodeFeedSyncColumns = []string{"name", "description", "read_order", "publish_timestamp"}

// saveEpisodesFromFeed persists p.Episodes (set by syncNewData), splitting
// brand-new episodes (safe to insert in full) from already-existing ones
// (restricted to episodeFeedSyncColumns — see its doc comment, and skipped
// entirely unless syncNewData saw them change — see feedChangedEpisodeIDs).
func (p *Podcast) saveEpisodesFromFeed(db *gorm.DB) error {
	var newEpisodes []*Episode
	var existingEpisodes []*Episode
	for _, ep := range p.Episodes {
		if _, existed := p.preExistingEpisodeIDs[ep.Id]; existed {
			existingEpisodes = append(existingEpisodes, ep)
		} else {
			newEpisodes = append(newEpisodes, ep)
		}
	}

	if len(newEpisodes) > 0 {
		if err := db.Save(&newEpisodes).Error; err != nil {
			return fmt.Errorf("insert new episodes: %w", err)
		}
	}
	for _, ep := range existingEpisodes {
		if p.feedChangedEpisodeIDs != nil {
			if _, changed := p.feedChangedEpisodeIDs[ep.Id]; !changed {
				continue
			}
		}
		if err := db.Model(&Episode{}).
			Where("podcast_id = ? AND id = ?", ep.PodcastID, ep.Id).
			Select(episodeFeedSyncColumns).
			Updates(ep).Error; err != nil {
			return fmt.Errorf("update existing episode %s: %w", ep.Id, err)
		}
	}
	return nil
}

func (p *Podcast) fillEpisodeMap() {
	if p.episodesMap == nil {
		p.episodesMap = make(map[string]*Episode)
	}
	for _, e := range p.Episodes {
		p.episodesMap[e.Id] = e
	}
}
