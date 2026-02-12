package main

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/gin-gonic/gin"
	"golang.org/x/sys/windows"
)

const (
	netEaseWindowClass = "OrpheusBrowserHost"
	tencentWindowClass = "QQMusic_Daemon_Wnd"

	netEaseDll = "cloudmusic.dll"
	tencentDll = "QQMusic.dll"

	netEaseAudioPlayerPattern = "48 8D 0D ? ? ? ? E8 ? ? ? ? 48 8D 0D ? ? ? ? E8 ? ? ? ? 90 48 8D 0D ? ? ? ? E8 ? ? ? ? 48 8D 05 ? ? ? ? 48 8D A5 ? ? ? ? 5F 5D C3 CC CC CC CC CC 48 89 4C 24 ? 55 57 48 81 EC ? ? ? ? 48 8D 6C 24 ? 48 8D 7C 24"
	netEaseSchedulePattern    = "66 0F 2E 0D ? ? ? ? 7A ? 75 ? 66 0F 2E 15"
	tencentCurrentSongPattern = "A2 ? ? ? ? A3 ? ? ? ? C7 05 ? ? ? ? ? ? ? ? A2 ? ? ? ? A3 ? ? ? ? C7 05 ? ? ? ? ? ? ? ? A2 ? ? ? ? A3"
)

type PlayerInfo struct {
	ID       string
	Title    string
	Artists  string
	Schedule float64
	Duration float64
	Pause    bool
	Source   string
	Lyric    string
	TLyric   string
}

type apiResponse struct {
	Progress     float64    `json:"progress"`
	Title        string     `json:"title"`
	Artist       string     `json:"artist"`
	Source       string     `json:"source"`
	Elapsed      string     `json:"elapsed"`
	Duration     string     `json:"duration"`
	PositionText string     `json:"position"`
	Status       string     `json:"status"`
	Lyric        string     `json:"lyric"`
	TLyric       string     `json:"tlyric"`
	Debug        *debugInfo `json:"debug,omitempty"`
}

type debugInfo struct {
	QQSongMid      string   `json:"qq_songmid,omitempty"`
	LyricStatus    string   `json:"lyric_status,omitempty"`
	RawLyricLines  []string `json:"raw_lyric,omitempty"`
	RawTLyricLines []string `json:"raw_tlyric,omitempty"`
	RawLyricSize   int      `json:"raw_lyric_size,omitempty"`
	Error          string   `json:"error,omitempty"`
}

func main() {
	gin.SetMode(gin.ReleaseMode)
	cache := &playerCache{}

	port := flag.Int("port", 8087, "listen port")
	flag.Parse()
	fmt.Println("Listening on port:", *port)

	router := gin.New()
	router.Use(gin.Recovery())

	router.GET("/", func(c *gin.Context) {
		info, dbg, err := cache.GetInfo()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		if info == nil {
			c.JSON(http.StatusOK, apiResponse{
				Progress:     0,
				Title:        "",
				Artist:       "",
				Source:       "none",
				Elapsed:      "00:00",
				Duration:     "00:00",
				PositionText: "00:00 / 00:00",
				Status:       "stopped",
				Lyric:        "",
				TLyric:       "",
				Debug:        &dbg,
			})
			return
		}

		progress := 0.0
		if info.Duration > 0 {
			progress = (info.Schedule / info.Duration) * 100
		}
		progress = clamp(progress, 0, 100)
		progress = math.Round(progress*100) / 100

		elapsed := formatDuration(info.Schedule)
		total := formatDuration(info.Duration)

		status := "playing"
		if info.Pause {
			status = "paused"
		}

		c.JSON(http.StatusOK, apiResponse{
			Progress:     progress,
			Title:        info.Title,
			Artist:       info.Artists,
			Source:       info.Source,
			Elapsed:      elapsed,
			Duration:     total,
			PositionText: elapsed + " / " + total,
			Status:       status,
			Lyric:        info.Lyric,
			TLyric:       info.TLyric,
			Debug:        &dbg,
		})
	})

	if err := router.Run(fmt.Sprintf(":%d", *port)); err != nil {
		log.Fatal(err)
	}
}

func clamp(v, min, max float64) float64 {
	return math.Max(min, math.Min(max, v))
}

func formatDuration(seconds float64) string {
	if seconds <= 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return "00:00"
	}
	total := int(seconds + 0.5)
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	if h > 0 {
		return formatTwo(h) + ":" + formatTwo(m) + ":" + formatTwo(s)
	}
	return formatTwo(m) + ":" + formatTwo(s)
}

func formatTwo(v int) string {
	if v < 10 {
		return "0" + strconv.Itoa(v)
	}
	return strconv.Itoa(v)
}

type lyricLine struct {
	Time float64
	Text string
}

type lyricsCache struct {
	mu        sync.Mutex
	source    string
	id        string
	title     string
	artist    string
	qqSongMid string
	lastFetch time.Time
	lines     []lyricLine
	tlines    []lyricLine
	lastDebug debugInfo
}

const (
	lyricRetryInterval   = 10 * time.Second
	lyricRefreshInterval = 10 * time.Minute
)

var lyricHTTPClient = &http.Client{Timeout: 8 * time.Second}

func (c *lyricsCache) GetLine(info *PlayerInfo) (string, string, debugInfo) {
	if info == nil || info.ID == "" || info.Source == "" {
		return "", "", debugInfo{LyricStatus: "no_song"}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if info.Source != c.source || info.ID != c.id || info.Title != c.title || info.Artists != c.artist {
		c.resetLocked()
		c.source = info.Source
		c.id = info.ID
		c.title = info.Title
		c.artist = info.Artists
	}

	now := time.Now()
	needFetch := c.lastFetch.IsZero() ||
		(len(c.lines) == 0 && now.Sub(c.lastFetch) >= lyricRetryInterval) ||
		(now.Sub(c.lastFetch) >= lyricRefreshInterval)

	if needFetch {
		lines, tlines, mid, dbg, err := fetchLyricLines(info, c.qqSongMid)
		c.lastFetch = now
		if err == nil && len(lines) > 0 {
			c.lines = lines
		}
		if err == nil {
			c.tlines = tlines
		}
		if mid != "" {
			c.qqSongMid = mid
		}
		if dbg.LyricStatus != "" {
			c.lastDebug = dbg
		}
	}

	return currentLyricLine(c.lines, info.Schedule), currentLyricLine(c.tlines, info.Schedule), c.lastDebug
}

func (c *lyricsCache) resetLocked() {
	c.source = ""
	c.id = ""
	c.title = ""
	c.artist = ""
	c.qqSongMid = ""
	c.lastFetch = time.Time{}
	c.lines = nil
	c.tlines = nil
	c.lastDebug = debugInfo{}
}

func fetchLyricLines(info *PlayerInfo, qqMid string) ([]lyricLine, []lyricLine, string, debugInfo, error) {
	switch info.Source {
	case "netease":
		lines, tlines, err := fetchNetEaseLyricLines(info.ID)
		if err != nil {
			return nil, nil, "", debugInfo{LyricStatus: "netease_error", Error: err.Error()}, err
		}
		return lines, tlines, "", debugInfo{
			LyricStatus:    "netease_ok",
			RawLyricLines:  toRawLyricLines(lines),
			RawTLyricLines: toRawLyricLines(tlines),
			RawLyricSize:   len(lines),
		}, nil
	case "tencent":
		mid := qqMid
		if mid == "" && isQQSongMid(info.ID) {
			mid = info.ID
		}
		if mid == "" {
			found, err := fetchQQSongMidBySearch(info.Title, info.Artists)
			if err != nil {
				return nil, nil, "", debugInfo{LyricStatus: "qq_search_error", Error: err.Error()}, err
			}
			mid = found
		}
		if mid == "" {
			return nil, nil, "", debugInfo{LyricStatus: "qq_mid_not_found"}, errors.New("qq songmid not found")
		}
		lines, err := fetchQQMusicLyricLines(mid)
		if err != nil {
			return nil, nil, mid, debugInfo{QQSongMid: mid, LyricStatus: "qq_lyric_error", Error: err.Error()}, err
		}
		return lines, nil, mid, debugInfo{
			QQSongMid:     mid,
			LyricStatus:   "qq_lyric_ok",
			RawLyricLines: toRawLyricLines(lines),
			RawLyricSize:  len(lines),
		}, nil
	default:
		return nil, nil, "", debugInfo{LyricStatus: "unsupported_source"}, errors.New("unsupported source")
	}
}

func fetchNetEaseLyricLines(id string) ([]lyricLine, []lyricLine, error) {
	if id == "" {
		return nil, nil, errors.New("netease id empty")
	}
	endpoint := "https://music.163.com/api/song/lyric?os=pc&id=" + url.QueryEscape(id) + "&lv=-1&kv=-1&tv=-1"
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, nil, err
	}
	setCommonHeaders(req, "https://music.163.com/")

	body, err := doRequest(req)
	if err != nil {
		return nil, nil, err
	}

	var resp struct {
		Lrc struct {
			Lyric string `json:"lyric"`
		} `json:"lrc"`
		TLyric struct {
			Lyric string `json:"lyric"`
		} `json:"tlyric"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, nil, err
	}
	raw := resp.Lrc.Lyric
	if strings.TrimSpace(raw) == "" {
		return nil, nil, errors.New("empty lyric")
	}

	lines := parseLRC(raw)
	if len(lines) == 0 {
		return nil, nil, errors.New("no lyric lines")
	}
	tlyric := resp.TLyric.Lyric
	var tlines []lyricLine
	if strings.TrimSpace(tlyric) != "" {
		tlines = parseLRC(tlyric)
	}
	return lines, tlines, nil
}

func fetchQQSongMidBySearch(title, artist string) (string, error) {
	query := strings.TrimSpace(strings.TrimSpace(title) + " " + firstArtist(artist))
	if query == "" {
		return "", errors.New("empty query")
	}

	payload := map[string]any{
		"comm": map[string]any{
			"ct": 24,
			"cv": 0,
		},
		"req_1": map[string]any{
			"method": "DoSearchForQQMusicMobile",
			"module": "music.search.SearchCgiService",
			"param": map[string]any{
				"search_type":  0,
				"query":        query,
				"page_num":     1,
				"num_per_page": 10,
				"highlight":    0,
				"grp":          1,
			},
		},
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	endpoint := "https://u.y.qq.com/cgi-bin/musicu.fcg?format=json"
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(string(payloadBytes)))
	if err != nil {
		return "", err
	}
	setCommonHeaders(req, "https://y.qq.com/")
	req.Header.Set("Content-Type", "application/json;charset=UTF-8")

	body, err := doRequest(req)
	if err != nil {
		// fallback to legacy search api
		mid, fallbackErr := fetchQQSongMidByClientSearch(query)
		if fallbackErr == nil && mid != "" {
			return mid, nil
		}
		// fallback to search_for_qq_cp
		mid, fallbackErr = fetchQQSongMidBySearchForQQCP(query)
		if fallbackErr == nil && mid != "" {
			return mid, nil
		}
		if fallbackErr != nil {
			return "", fallbackErr
		}
		return "", err
	}

	candidates := parseQQSearchCandidates(body)
	if len(candidates) == 0 {
		// fallback to legacy search api
		mid, err := fetchQQSongMidByClientSearch(query)
		if err == nil && mid != "" {
			return mid, nil
		}
		mid, err = fetchQQSongMidBySearchForQQCP(query)
		if err != nil {
			return "", err
		}
		if mid == "" {
			return "", errors.New("qq search empty")
		}
		return mid, nil
	}

	return pickBestQQSongMid(candidates, title, artist), nil
}

type qqSongCandidate struct {
	Mid     string
	Title   string
	Artists []string
}

func parseQQSearchCandidates(body []byte) []qqSongCandidate {
	var root map[string]any
	if err := json.Unmarshal(trimJSONP(body), &root); err != nil {
		return nil
	}
	req1 := asMap(root["req_1"])
	data := asMap(req1["data"])
	bodyMap := asMap(data["body"])
	if bodyMap == nil {
		return nil
	}

	list := extractQQSongList(bodyMap)
	if len(list) == 0 {
		return nil
	}

	var candidates []qqSongCandidate
	for _, item := range list {
		m := asMap(item)
		if m == nil {
			continue
		}
		mid := firstString(m, "mid", "songmid", "song_mid")
		title := firstString(m, "name", "title", "songname", "song_name")
		if mid == "" || title == "" {
			continue
		}
		candidates = append(candidates, qqSongCandidate{
			Mid:     mid,
			Title:   title,
			Artists: extractQQArtists(m),
		})
	}

	return candidates
}

func extractQQSongList(body map[string]any) []any {
	for _, key := range []string{"song", "item_song", "songlist", "item_songlist"} {
		if m := asMap(body[key]); m != nil {
			if list := asSlice(m["list"]); len(list) > 0 {
				return list
			}
		}
	}
	if list := asSlice(body["list"]); len(list) > 0 {
		return list
	}
	return nil
}

func pickBestQQSongMid(candidates []qqSongCandidate, title, artist string) string {
	if len(candidates) == 0 {
		return ""
	}

	targetTitle := normalizeText(title)
	targetArtist := normalizeText(firstArtist(artist))

	bestScore := -1
	bestMid := ""

	for _, c := range candidates {
		if c.Mid == "" {
			continue
		}
		score := 0
		cTitle := normalizeText(c.Title)
		cArtist := normalizeText(strings.Join(c.Artists, " "))

		if targetTitle != "" {
			if cTitle == targetTitle {
				score += 3
			} else if strings.Contains(cTitle, targetTitle) {
				score += 2
			}
		}
		if targetArtist != "" && strings.Contains(cArtist, targetArtist) {
			score += 2
		}

		if score > bestScore {
			bestScore = score
			bestMid = c.Mid
		}
	}

	if bestMid == "" {
		return candidates[0].Mid
	}
	return bestMid
}

func fetchQQMusicLyricLines(mid string) ([]lyricLine, error) {
	endpoint := "https://c.y.qq.com/lyric/fcgi-bin/fcg_query_lyric_new.fcg?format=json&songmid=" + url.QueryEscape(mid) + "&nobase64=1&g_tk=5381&loginUin=0"
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	setCommonHeaders(req, "https://y.qq.com/portal/player.html")

	body, err := doRequest(req)
	if err != nil {
		return nil, err
	}

	lyric := extractLyricFromQQ(body)
	if strings.TrimSpace(lyric) == "" {
		return nil, errors.New("empty lyric")
	}

	lyric = decodeMaybeBase64(lyric)
	lines := parseLRC(lyric)
	if len(lines) == 0 {
		return nil, errors.New("no lyric lines")
	}

	return lines, nil
}

func extractLyricFromQQ(body []byte) string {
	trimmed := trimJSONP(body)
	var root map[string]any
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return ""
	}
	if v, ok := root["lyric"].(string); ok {
		return v
	}
	if data := asMap(root["data"]); data != nil {
		if v, ok := data["lyric"].(string); ok {
			return v
		}
	}
	return ""
}

func decodeMaybeBase64(text string) string {
	trimmed := strings.TrimSpace(text)
	if strings.Contains(trimmed, "[") && strings.Contains(trimmed, "]") {
		return trimmed
	}
	decoded, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return trimmed
	}
	if utf8.Valid(decoded) {
		return string(decoded)
	}
	return trimmed
}

func fetchQQSongMidByClientSearch(query string) (string, error) {
	endpoint := "https://c.y.qq.com/soso/fcgi-bin/client_search_cp?format=json&inCharset=utf-8&outCharset=utf-8&ct=24&qqmusic_ver=1298&new_json=1&remoteplace=txt.yqq.song&searchid=0&t=0&aggr=1&cr=1&catZhida=1&lossless=0&flag_qc=0&p=1&n=10&w=" + url.QueryEscape(query)
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	setCommonHeaders(req, "https://y.qq.com/portal/search.html")

	body, err := doRequest(req)
	if err != nil {
		return "", err
	}

	trimmed := trimJSONP(body)
	var root map[string]any
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return "", err
	}

	data := asMap(root["data"])
	if data == nil {
		return "", errors.New("qq search data empty")
	}
	song := asMap(data["song"])
	if song == nil {
		return "", errors.New("qq search song empty")
	}
	list := asSlice(song["list"])
	if len(list) == 0 {
		return "", errors.New("qq search list empty")
	}

	item := asMap(list[0])
	if item == nil {
		return "", errors.New("qq search item empty")
	}
	mid := firstString(item, "mid", "songmid", "song_mid")
	if mid == "" {
		return "", errors.New("qq search mid empty")
	}
	return mid, nil
}

func fetchQQSongMidBySearchForQQCP(query string) (string, error) {
	endpoint := "https://c.y.qq.com/soso/fcgi-bin/search_for_qq_cp?format=json&inCharset=utf-8&outCharset=utf-8&ct=24&qqmusic_ver=1298&remoteplace=txt.yqq.song&searchid=0&t=0&aggr=1&cr=1&catZhida=1&lossless=0&flag_qc=0&p=1&n=10&w=" + url.QueryEscape(query)
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	setCommonHeaders(req, "https://y.qq.com/portal/search.html")

	body, err := doRequest(req)
	if err != nil {
		return "", err
	}

	trimmed := trimJSONP(body)
	var root map[string]any
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return "", err
	}

	data := asMap(root["data"])
	if data == nil {
		return "", errors.New("qq search data empty")
	}
	song := asMap(data["song"])
	if song == nil {
		return "", errors.New("qq search song empty")
	}
	list := asSlice(song["list"])
	if len(list) == 0 {
		return "", errors.New("qq search list empty")
	}

	item := asMap(list[0])
	if item == nil {
		return "", errors.New("qq search item empty")
	}
	mid := firstString(item, "mid", "songmid", "song_mid")
	if mid == "" {
		return "", errors.New("qq search mid empty")
	}
	return mid, nil
}

func trimJSONP(body []byte) []byte {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return []byte{}
	}
	if strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[") {
		return []byte(text)
	}
	start := strings.IndexByte(text, '(')
	end := strings.LastIndexByte(text, ')')
	if start >= 0 && end > start {
		return []byte(text[start+1 : end])
	}
	return []byte(text)
}

func setCommonHeaders(req *http.Request, referer string) {
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	if referer != "" {
		req.Header.Set("Referer", referer)
		req.Header.Set("Origin", referer)
	}
}

func doRequest(req *http.Request) ([]byte, error) {
	resp, err := lyricHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("http status %d (%s)", resp.StatusCode, req.URL.String())
	}

	return io.ReadAll(io.LimitReader(resp.Body, 2<<20))
}

func firstArtist(artists string) string {
	if artists == "" {
		return ""
	}
	parts := strings.FieldsFunc(artists, func(r rune) bool {
		switch r {
		case ',', '/', '&', ';', '|', '、':
			return true
		default:
			return false
		}
	})
	if len(parts) == 0 {
		return strings.TrimSpace(artists)
	}
	return strings.TrimSpace(parts[0])
}

func normalizeText(text string) string {
	text = strings.ToLower(text)
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		if r >= 'a' && r <= 'z' {
			return r
		}
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		if r >= 0x4E00 && r <= 0x9FFF {
			return r
		}
		return -1
	}, text)
}

func isQQSongMid(id string) bool {
	if id == "" {
		return false
	}
	hasAlpha := false
	for _, r := range id {
		switch {
		case r >= '0' && r <= '9':
			continue
		case r >= 'a' && r <= 'z':
			hasAlpha = true
		case r >= 'A' && r <= 'Z':
			hasAlpha = true
		default:
			return false
		}
	}
	return hasAlpha
}

func asMap(value any) map[string]any {
	if value == nil {
		return nil
	}
	if m, ok := value.(map[string]any); ok {
		return m
	}
	return nil
}

func asSlice(value any) []any {
	if value == nil {
		return nil
	}
	if s, ok := value.([]any); ok {
		return s
	}
	return nil
}

func firstString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := m[key]; ok {
			if s, ok := v.(string); ok {
				return s
			}
		}
	}
	return ""
}

func extractQQArtists(m map[string]any) []string {
	if singers := asSlice(m["singer"]); len(singers) > 0 {
		var out []string
		for _, item := range singers {
			singer := asMap(item)
			if singer == nil {
				continue
			}
			if name := firstString(singer, "name"); name != "" {
				out = append(out, name)
			}
		}
		if len(out) > 0 {
			return out
		}
	}

	if name := firstString(m, "singername", "singer_name", "singer"); name != "" {
		parts := strings.FieldsFunc(name, func(r rune) bool {
			switch r {
			case ',', '/', '&', ';', '|', '、':
				return true
			default:
				return false
			}
		})
		return parts
	}

	return nil
}

func parseLRC(text string) []lyricLine {
	var lines []lyricLine
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")

	tagRe := regexp.MustCompile(`\[(\d{1,2}):(\d{2})(?:[.:](\d{1,3}))?\]`)

	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}

		matches := tagRe.FindAllStringSubmatch(line, -1)
		if len(matches) == 0 {
			continue
		}

		content := strings.TrimSpace(tagRe.ReplaceAllString(line, ""))
		if content == "" {
			continue
		}

		for _, m := range matches {
			t, ok := parseTimeTag(m[1], m[2], m[3])
			if !ok {
				continue
			}
			lines = append(lines, lyricLine{
				Time: t,
				Text: content,
			})
		}
	}

	sort.Slice(lines, func(i, j int) bool {
		return lines[i].Time < lines[j].Time
	})

	return lines
}

func toRawLyricLines(lines []lyricLine) []string {
	if len(lines) == 0 {
		return nil
	}
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		out = append(out, line.Text)
	}
	return out
}

func parseTimeTag(minStr, secStr, fracStr string) (float64, bool) {
	minutes, err := strconv.Atoi(minStr)
	if err != nil {
		return 0, false
	}
	seconds, err := strconv.Atoi(secStr)
	if err != nil {
		return 0, false
	}
	fraction := 0
	if fracStr != "" {
		fraction, _ = strconv.Atoi(fracStr)
		switch len(fracStr) {
		case 1:
			fraction *= 100
		case 2:
			fraction *= 10
		}
	}
	total := float64(minutes*60+seconds) + float64(fraction)/1000.0
	return total, true
}

func currentLyricLine(lines []lyricLine, position float64) string {
	if len(lines) == 0 {
		return ""
	}
	if position < lines[0].Time {
		return ""
	}

	idx := sort.Search(len(lines), func(i int) bool {
		return lines[i].Time > position
	})
	if idx == 0 {
		return ""
	}
	return lines[idx-1].Text
}

type playerCache struct {
	mu      sync.Mutex
	netease *netEasePlayer
	tencent *tencentPlayer
	lyrics  *lyricsCache
}

func (p *playerCache) GetInfo() (*PlayerInfo, debugInfo, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.lyrics == nil {
		p.lyrics = &lyricsCache{}
	}

	if pid, ok := findProcessByWindowClass(netEaseWindowClass); ok {
		if p.netease == nil || p.netease.pid != pid {
			if p.netease != nil {
				p.netease.Close()
			}
			player, err := newNetEasePlayer(pid)
			if err != nil {
				log.Printf("netease init failed: %v", err)
				p.netease = nil
			} else {
				p.netease = player
			}
		}

		if p.netease != nil {
			info, err := p.netease.GetPlayerInfo()
			if err != nil {
				return nil, debugInfo{}, err
			}
			if info != nil {
				info.Source = "netease"
				line, tline, dbg := p.lyrics.GetLine(info)
				info.Lyric = line
				info.TLyric = tline
				return info, dbg, nil
			}
		}
	}

	if pid, ok := findProcessByWindowClass(tencentWindowClass); ok {
		if p.tencent == nil || p.tencent.pid != pid {
			if p.tencent != nil {
				p.tencent.Close()
			}
			player, err := newTencentPlayer(pid)
			if err != nil {
				log.Printf("tencent init failed: %v", err)
				p.tencent = nil
			} else {
				p.tencent = player
			}
		}

		if p.tencent != nil {
			info, err := p.tencent.GetPlayerInfo()
			if err != nil {
				return nil, debugInfo{}, err
			}
			if info != nil {
				info.Source = "tencent"
				line, tline, dbg := p.lyrics.GetLine(info)
				info.Lyric = line
				info.TLyric = tline
				return info, dbg, nil
			}
		}
	}

	return nil, debugInfo{LyricStatus: "no_player"}, nil
}

type netEasePlayer struct {
	pid            uint32
	process        *processMemory
	audioPlayerPtr uintptr
	schedulePtr    uintptr
	playlistPath   string
}

func newNetEasePlayer(pid uint32) (*netEasePlayer, error) {
	process, err := openProcessMemory(pid)
	if err != nil {
		return nil, err
	}

	base, err := getModuleBase(pid, netEaseDll)
	if err != nil {
		process.Close()
		return nil, err
	}

	audioPatternAddr, err := findPatternInModule(process, base, netEaseAudioPlayerPattern)
	if err != nil {
		process.Close()
		return nil, err
	}
	textAddress := audioPatternAddr + 3
	disp, err := process.ReadInt32(textAddress)
	if err != nil {
		process.Close()
		return nil, err
	}
	audioPlayerPtr := uintptr(int64(textAddress) + int64(disp) + 4)

	schedulePatternAddr, err := findPatternInModule(process, base, netEaseSchedulePattern)
	if err != nil {
		process.Close()
		return nil, err
	}
	scheduleText := schedulePatternAddr + 4
	scheduleDisp, err := process.ReadInt32(scheduleText)
	if err != nil {
		process.Close()
		return nil, err
	}
	schedulePtr := uintptr(int64(scheduleText) + int64(scheduleDisp) + 4)

	playlistPath := filepath.Join(os.Getenv("LOCALAPPDATA"), "NetEase", "CloudMusic", "WebData", "file", "playingList")

	return &netEasePlayer{
		pid:            pid,
		process:        process,
		audioPlayerPtr: audioPlayerPtr,
		schedulePtr:    schedulePtr,
		playlistPath:   playlistPath,
	}, nil
}

func (p *netEasePlayer) Close() {
	if p.process != nil {
		p.process.Close()
	}
}

func (p *netEasePlayer) GetPlayerInfo() (*PlayerInfo, error) {
	data, err := os.ReadFile(p.playlistPath)
	if err != nil {
		return nil, nil
	}

	var playlist netEasePlaylist
	if err := json.Unmarshal(data, &playlist); err != nil {
		return nil, nil
	}

	if len(playlist.List) == 0 {
		return nil, nil
	}

	status, err := p.getPlayerStatus()
	if err != nil {
		return nil, err
	}
	if status == netEaseStatusWaiting {
		return nil, nil
	}

	identity, err := p.getCurrentSongID()
	if err != nil || identity == "" {
		return nil, nil
	}

	var track *netEaseTrack
	for i := range playlist.List {
		if playlist.List[i].ID == identity {
			track = &playlist.List[i].Track
			break
		}
	}
	if track == nil {
		return nil, nil
	}

	schedule, err := p.getSchedule()
	if err != nil {
		return nil, err
	}

	duration, err := p.getDuration()
	if err != nil {
		return nil, err
	}

	artists := make([]string, 0, len(track.Artists))
	for _, artist := range track.Artists {
		if artist.Name != "" {
			artists = append(artists, artist.Name)
		}
	}

	return &PlayerInfo{
		ID:       identity,
		Title:    track.Name,
		Artists:  strings.Join(artists, ","),
		Schedule: schedule,
		Duration: duration,
		Pause:    status == netEaseStatusPaused,
	}, nil
}

type netEaseStatus int32

const (
	netEaseStatusWaiting netEaseStatus = 0
	netEaseStatusPlaying netEaseStatus = 1
	netEaseStatusPaused  netEaseStatus = 2
)

func (p *netEasePlayer) getSchedule() (float64, error) {
	return p.process.ReadDouble(p.schedulePtr)
}

func (p *netEasePlayer) getPlayerStatus() (netEaseStatus, error) {
	status, err := p.process.ReadInt32(p.audioPlayerPtr + 0x60)
	if err != nil {
		return 0, err
	}
	return netEaseStatus(status), nil
}

func (p *netEasePlayer) getDuration() (float64, error) {
	return p.process.ReadDouble(p.audioPlayerPtr + 0xA8)
}

func (p *netEasePlayer) getCurrentSongID() (string, error) {
	audioPlayInfo, err := p.process.ReadInt64(p.audioPlayerPtr + 0x50)
	if err != nil || audioPlayInfo == 0 {
		return "", err
	}

	strPtr := uintptr(audioPlayInfo + 0x10)
	strLength, err := p.process.ReadInt64(strPtr + 0x10)
	if err != nil || strLength <= 0 {
		return "", err
	}

	var buf []byte
	if strLength <= 15 {
		buf, err = p.process.ReadBytes(strPtr, int(strLength))
	} else {
		strAddress, err2 := p.process.ReadInt64(strPtr)
		if err2 != nil {
			return "", err2
		}
		buf, err = p.process.ReadBytes(uintptr(strAddress), int(strLength))
	}
	if err != nil {
		return "", err
	}

	value := string(buf)
	if idx := strings.IndexByte(value, '_'); idx >= 0 {
		value = value[:idx]
	}
	return value, nil
}

type netEasePlaylist struct {
	List []netEaseItem `json:"list"`
}

type netEaseItem struct {
	ID    string       `json:"id"`
	Track netEaseTrack `json:"track"`
}

type netEaseTrack struct {
	Name    string           `json:"name"`
	Artists []netEaseArtist  `json:"artists"`
	Album   netEaseAlbumInfo `json:"album"`
}

type netEaseArtist struct {
	Name string `json:"name"`
}

type netEaseAlbumInfo struct {
	Name  string `json:"name"`
	Cover string `json:"cover"`
}

type tencentPlayer struct {
	pid                uint32
	process            *processMemory
	currentSongInfoPtr uintptr
}

const tencentStdStringSize = 0x18

func newTencentPlayer(pid uint32) (*tencentPlayer, error) {
	process, err := openProcessMemory(pid)
	if err != nil {
		return nil, err
	}

	base, err := getModuleBase(pid, tencentDll)
	if err != nil {
		process.Close()
		return nil, err
	}

	patternAddr, err := findPatternInModule(process, base, tencentCurrentSongPattern)
	if err != nil {
		process.Close()
		return nil, err
	}

	currentSongAddr, err := process.ReadInt32(patternAddr + 1)
	if err != nil {
		process.Close()
		return nil, err
	}

	return &tencentPlayer{
		pid:                pid,
		process:            process,
		currentSongInfoPtr: uintptr(uint32(currentSongAddr)),
	}, nil
}

func (p *tencentPlayer) Close() {
	if p.process != nil {
		p.process.Close()
	}
}

func (p *tencentPlayer) GetPlayerInfo() (*PlayerInfo, error) {
	id, err := p.getSongIdentity()
	if err != nil || id == 0 {
		return nil, nil
	}

	title, err := p.readStdString(p.currentSongInfoPtr)
	if err != nil {
		return nil, err
	}

	artist, err := p.readStdString(p.currentSongInfoPtr + tencentStdStringSize)
	if err != nil {
		return nil, err
	}

	durationMs, err := p.getSongDuration()
	if err != nil {
		return nil, err
	}

	scheduleMs, err := p.getSongSchedule()
	if err != nil {
		return nil, err
	}

	paused, err := p.isPaused()
	if err != nil {
		return nil, err
	}

	return &PlayerInfo{
		ID:       strconv.FormatUint(uint64(id), 10),
		Title:    title,
		Artists:  artist,
		Schedule: float64(scheduleMs) * 0.001,
		Duration: float64(durationMs) * 0.001,
		Pause:    paused,
	}, nil
}

func (p *tencentPlayer) getSongIdentity() (uint32, error) {
	return p.process.ReadUInt32(p.currentSongInfoPtr + (tencentStdStringSize * 4))
}

func (p *tencentPlayer) getSongDuration() (int32, error) {
	return p.process.ReadInt32(p.currentSongInfoPtr + (tencentStdStringSize * 4) + 8)
}

func (p *tencentPlayer) getSongSchedule() (int32, error) {
	return p.process.ReadInt32(p.currentSongInfoPtr + (tencentStdStringSize * 4) + 12)
}

func (p *tencentPlayer) isPaused() (bool, error) {
	status, err := p.process.ReadInt32(p.currentSongInfoPtr + (tencentStdStringSize * 4) + 16)
	if err != nil {
		return false, err
	}
	return status == 0, nil
}

func (p *tencentPlayer) readStdString(address uintptr) (string, error) {
	length, err := p.process.ReadInt32(address + 0x10)
	if err != nil || length <= 0 {
		return "", err
	}

	var buf []byte
	if length <= 15 {
		buf, err = p.process.ReadBytes(address, int(length))
	} else {
		strAddress, err2 := p.process.ReadInt32(address)
		if err2 != nil {
			return "", err2
		}
		buf, err = p.process.ReadBytes(uintptr(uint32(strAddress)), int(length))
	}
	if err != nil {
		return "", err
	}

	return string(buf), nil
}

type processMemory struct {
	handle windows.Handle
}

func openProcessMemory(pid uint32) (*processMemory, error) {
	handle, err := windows.OpenProcess(windows.PROCESS_VM_READ|windows.PROCESS_QUERY_INFORMATION, false, pid)
	if err != nil {
		return nil, err
	}
	return &processMemory{handle: handle}, nil
}

func (p *processMemory) Close() {
	if p.handle != 0 {
		_ = windows.CloseHandle(p.handle)
		p.handle = 0
	}
}

func (p *processMemory) ReadBytes(address uintptr, length int) ([]byte, error) {
	if length <= 0 {
		return []byte{}, nil
	}
	buf := make([]byte, length)
	var read uintptr
	err := windows.ReadProcessMemory(p.handle, address, &buf[0], uintptr(length), &read)
	if err != nil {
		return nil, err
	}
	return buf[:read], nil
}

func (p *processMemory) ReadInt16(address uintptr) (int16, error) {
	b, err := p.readSized(address, 2)
	if err != nil {
		return 0, err
	}
	return int16(binary.LittleEndian.Uint16(b)), nil
}

func (p *processMemory) ReadInt32(address uintptr) (int32, error) {
	b, err := p.readSized(address, 4)
	if err != nil {
		return 0, err
	}
	return int32(binary.LittleEndian.Uint32(b)), nil
}

func (p *processMemory) ReadUInt32(address uintptr) (uint32, error) {
	b, err := p.readSized(address, 4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b), nil
}

func (p *processMemory) ReadInt64(address uintptr) (int64, error) {
	b, err := p.readSized(address, 8)
	if err != nil {
		return 0, err
	}
	return int64(binary.LittleEndian.Uint64(b)), nil
}

func (p *processMemory) ReadDouble(address uintptr) (float64, error) {
	b, err := p.readSized(address, 8)
	if err != nil {
		return 0, err
	}
	return math.Float64frombits(binary.LittleEndian.Uint64(b)), nil
}

func (p *processMemory) readSized(address uintptr, size int) ([]byte, error) {
	b, err := p.ReadBytes(address, size)
	if err != nil {
		return nil, err
	}
	if len(b) < size {
		return nil, io.ErrUnexpectedEOF
	}
	return b, nil
}

func findProcessByWindowClass(className string) (uint32, bool) {
	found := uint32(0)
	cb := windows.NewCallback(func(hwnd uintptr, lparam uintptr) uintptr {
		name := getWindowClassName(hwnd)
		if name == className {
			pid := getWindowProcessID(hwnd)
			if pid != 0 {
				found = pid
				return 0
			}
		}
		return 1
	})
	_, _, _ = procEnumWindows.Call(cb, 0)
	return found, found != 0
}

var (
	user32                 = windows.NewLazySystemDLL("user32.dll")
	procEnumWindows        = user32.NewProc("EnumWindows")
	procGetClassNameW      = user32.NewProc("GetClassNameW")
	procGetWindowThreadPID = user32.NewProc("GetWindowThreadProcessId")
)

func getWindowClassName(hwnd uintptr) string {
	buf := make([]uint16, 256)
	ret, _, _ := procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if ret == 0 {
		return ""
	}
	return windows.UTF16ToString(buf[:ret])
}

func getWindowProcessID(hwnd uintptr) uint32 {
	var pid uint32
	_, _, _ = procGetWindowThreadPID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	return pid
}

func findPatternInModule(proc *processMemory, base uintptr, pattern string) (uintptr, error) {
	bytes, err := parsePattern(pattern)
	if err != nil {
		return 0, err
	}

	ntOffset, err := proc.ReadInt32(base + 0x3C)
	if err != nil {
		return 0, err
	}
	ntHeader := base + uintptr(ntOffset)

	sections, err := proc.ReadInt16(ntHeader + 6)
	if err != nil {
		return 0, err
	}

	fileHeader := ntHeader + 4
	sectionSize, err := proc.ReadInt16(fileHeader + 16)
	if err != nil {
		return 0, err
	}
	optHeader := fileHeader + 20
	sectionHeader := optHeader + uintptr(sectionSize)

	cursor := sectionHeader
	for i := 0; i < int(sections); i++ {
		nameBytes, err := proc.ReadBytes(cursor, 8)
		if err != nil {
			return 0, err
		}
		name := strings.TrimRight(string(nameBytes), "\x00")

		if name == ".text" {
			offset, err := proc.ReadInt32(cursor + 12)
			if err != nil {
				return 0, err
			}
			size, err := proc.ReadInt32(cursor + 8)
			if err != nil {
				return 0, err
			}

			start := base + uintptr(offset)
			block, err := proc.ReadBytes(start, int(size))
			if err != nil {
				return 0, err
			}

			index := findPattern(block, bytes)
			if index >= 0 {
				return start + uintptr(index), nil
			}
			return 0, errors.New("pattern not found in .text")
		}

		cursor += 40
	}

	return 0, errors.New("text section not found")
}

func findPattern(block []byte, pattern []int) int {
	if len(pattern) == 0 || len(block) < len(pattern) {
		return -1
	}
	limit := len(block) - len(pattern)
	for i := 0; i <= limit; i++ {
		match := true
		for j, b := range pattern {
			if b < 0 {
				continue
			}
			if block[i+j] != byte(b) {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func parsePattern(pattern string) ([]int, error) {
	parts := strings.Fields(pattern)
	out := make([]int, 0, len(parts))
	for _, part := range parts {
		if strings.Contains(part, "?") {
			out = append(out, -1)
			continue
		}
		value, err := strconv.ParseUint(part, 16, 8)
		if err != nil {
			return nil, err
		}
		out = append(out, int(value))
	}
	return out, nil
}

func getModuleBase(pid uint32, moduleName string) (uintptr, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPMODULE|windows.TH32CS_SNAPMODULE32, pid)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(snapshot)

	var entry windows.ModuleEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))

	if err := windows.Module32First(snapshot, &entry); err != nil {
		return 0, err
	}

	for {
		name := windows.UTF16ToString(entry.Module[:])
		if strings.EqualFold(name, moduleName) {
			return uintptr(unsafe.Pointer(entry.ModBaseAddr)), nil
		}
		if err := windows.Module32Next(snapshot, &entry); err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				break
			}
			return 0, err
		}
	}

	return 0, errors.New("module not found: " + moduleName)
}
