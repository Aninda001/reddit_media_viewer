package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/PuerkitoBio/goquery"
	_ "github.com/joho/godotenv/autoload"
)

type Media struct {
	Kind string `json:"kind"` // "video", "image", "hls", etc.
	// Href   string   `json:"href,omitempty"`   // link wrapping the media (e.g. <a href="...">)
	Srcs   []string `json:"srcs,omitempty"`   // one or more source URLs (video sources, image src)
	Poster string   `json:"poster,omitempty"` // poster/thumbnail image for video
}

type Post struct {
	ID            string  `json:"id,omitempty"`
	Subreddit     string  `json:"subreddit,omitempty"`
	SubredditHref string  `json:"subreddit_href,omitempty"`
	Author        string  `json:"author,omitempty"`
	AuthorHref    string  `json:"author_href,omitempty"`
	Title         string  `json:"title,omitempty"`
	TitleHref     string  `json:"title_href,omitempty"`
	Media         []Media `json:"media,omitempty"`
	Next          string  `json:"next,omitempty"`
	Prev          string  `json:"prev,omitempty"`

	// needsRedditCache marks posts whose video came from a RedGifs source, so a
	// Reddit-hosted cached copy can be appended as a playback fallback.
	needsRedditCache bool
}

type PageLinks struct {
	Next string `json:"next,omitempty"`
	Prev string `json:"prev,omitempty"`
}

func transformMediaURL(redlibURL string) string {
	redlibURL = strings.TrimSpace(redlibURL)
	if redlibURL == "" {
		return ""
	}

	isGIF := strings.Contains(strings.ToLower(redlibURL), ".gif")

	// Pattern 1: previews. Reddit-hosted previews (/preview/pre/{id}...) carry the
	// original image's id, so non-GIF ones resolve to the full-size i.redd.it
	// file. External previews (/preview/external-pre/{hash}...) live on their
	// own CDN and keep their path + signed query.
	previewRe := regexp.MustCompile(`^/preview/((?:external-)?pre)/(.+)`)
	if matches := previewRe.FindStringSubmatch(redlibURL); len(matches) > 2 {
		previewType := matches[1]    // "pre" or "external-pre"
		pathWithParams := matches[2] // everything after pre/ including query params

		if previewType == "external-pre" || isGIF {
			return "https://" + previewType + "view.redd.it/" + pathWithParams
		}

		filename := pathWithParams
		if idx := strings.Index(filename, "?"); idx != -1 {
			filename = filename[:idx]
		}
		return "https://i.redd.it/" + filename
	}

	// Pattern 2: /img/{id}.{ext} -> https://i.redd.it/{id}.{ext}
	imgRe := regexp.MustCompile(`^/img/([^/?]+)`)
	if matches := imgRe.FindStringSubmatch(redlibURL); len(matches) > 1 {
		filename := matches[1]
		return "https://i.redd.it/" + filename
	}

	// Pattern 3: /hls/{id}/HLSPlaylist.m3u8 -> https://v.redd.it/{id}/HLSPlaylist.m3u8
	hlsRe := regexp.MustCompile(`^/hls/([^/]+)/(.+)`)
	if matches := hlsRe.FindStringSubmatch(redlibURL); len(matches) > 2 {
		videoID := matches[1]
		path := matches[2]
		return "https://v.redd.it/" + videoID + "/" + path
	}

	// Pattern 4: /vid/{id}/CMAF/... is redlib's proxy path for v.redd.it video
	// files. The CMAF MP4s need Reddit's signature when fetched directly, so
	// point at the unsigned HLS playlist for the same video instead; it
	// dedupes against the /hls/ source when redlib emits both.
	vidRe := regexp.MustCompile(`^/vid/([^/]+)/`)
	if matches := vidRe.FindStringSubmatch(redlibURL); len(matches) > 1 {
		return "https://v.redd.it/" + matches[1] + "/HLSPlaylist.m3u8"
	}

	redgifRe := regexp.MustCompile(`^/redgifs/([^/?]+)`)
	if matches := redgifRe.FindStringSubmatch(redlibURL); len(matches) > 1 {
		return redgifPlaylistURL(matches[1])
	}

	return redlibURL
}

// ---------------------------------------------------------------------------
// RedGifs
//
// Redlib renders a RedGifs post as /redgifs/<x>, where <x> is whatever Reddit
// stored in the post URL. Some posts carry the alphanumeric id that RedGifs'
// playlist endpoint accepts directly, others carry Reddit's numeric gif id,
// which the API only resolves after an authenticated lookup. Numeric ids are
// therefore mapped to their alphanumeric slug here and cached.
// ---------------------------------------------------------------------------

var (
	redgifHTTPClient = &http.Client{Timeout: 12 * time.Second}
	redgifDigitsRe   = regexp.MustCompile(`^\d+$`)
	redgifCanonRe    = regexp.MustCompile(`https?://(?:www\.)?redgifs\.com/watch/([A-Za-z0-9]+)`)

	redgifTokenMu  sync.Mutex
	redgifToken    string
	redgifTokenExp time.Time

	redgifSlugMu sync.RWMutex
	redgifSlugs  = map[string]string{}
)

func redgifAuthToken() (string, error) {
	redgifTokenMu.Lock()
	defer redgifTokenMu.Unlock()

	if redgifToken != "" && time.Now().Before(redgifTokenExp) {
		return redgifToken, nil
	}

	resp, err := redgifHTTPClient.Get("https://api.redgifs.com/v2/auth/temporary")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("redgifs auth status %d", resp.StatusCode)
	}

	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", err
	}
	if body.Token == "" {
		return "", fmt.Errorf("redgifs auth returned an empty token")
	}

	redgifToken = body.Token
	// The JWT lives 24h; refresh well before that.
	redgifTokenExp = time.Now().Add(12 * time.Hour)
	return redgifToken, nil
}

func redgifLookupAPI(numericID string) (string, error) {
	for attempt := 0; attempt < 2; attempt++ {
		token, err := redgifAuthToken()
		if err != nil {
			return "", err
		}

		req, err := http.NewRequest(http.MethodGet, "https://api.redgifs.com/v2/gifs/"+url.PathEscape(numericID), nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+token)

		resp, err := redgifHTTPClient.Do(req)
		if err != nil {
			return "", err
		}

		var body struct {
			Gif struct {
				ID string `json:"id"`
			} `json:"gif"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()

		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			// Cached token was rejected: drop it and try once more.
			redgifTokenMu.Lock()
			if redgifToken == token {
				redgifToken = ""
				redgifTokenExp = time.Time{}
			}
			redgifTokenMu.Unlock()
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("redgifs api status %d", resp.StatusCode)
		}
		if decodeErr != nil {
			return "", decodeErr
		}
		if body.Gif.ID == "" {
			return "", fmt.Errorf("redgifs api returned no id")
		}
		return body.Gif.ID, nil
	}
	return "", fmt.Errorf("redgifs api rejected the session token")
}

// redgifLookupWatch is a token-free fallback: the public watch page's
// canonical link carries the alphanumeric slug even for numeric ids.
func redgifLookupWatch(numericID string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, "https://www.redgifs.com/watch/"+url.PathEscape(numericID), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")

	resp, err := redgifHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("redgifs watch status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return "", err
	}
	match := redgifCanonRe.FindSubmatch(body)
	if len(match) < 2 {
		return "", fmt.Errorf("redgifs slug not found on watch page")
	}
	return string(match[1]), nil
}

func redgifSlugForNumeric(numericID string) (string, error) {
	redgifSlugMu.RLock()
	slug, ok := redgifSlugs[numericID]
	redgifSlugMu.RUnlock()
	if ok && slug != "" {
		return slug, nil
	}

	slug, err := redgifLookupAPI(numericID)
	if err != nil {
		log.Printf("redgifs API lookup failed for %s: %v (trying watch page)", numericID, err)
		slug, err = redgifLookupWatch(numericID)
	}
	if err != nil {
		return "", err
	}

	redgifSlugMu.Lock()
	redgifSlugs[numericID] = slug
	redgifSlugMu.Unlock()
	log.Printf("Resolved redgifs id %s -> %s", numericID, slug)
	return slug, nil
}

// redgifPlaylistURL returns the HLS playlist URL for a /redgifs/<id> src.
// Returns "" when a numeric id cannot be resolved, so callers drop the dead
// source instead of handing the player a 404 URL.
func redgifPlaylistURL(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	if redgifDigitsRe.MatchString(id) {
		slug, err := redgifSlugForNumeric(id)
		if err != nil {
			log.Printf("Failed to resolve numeric redgifs id %s: %v", id, err)
			return ""
		}
		id = slug
	}
	return "https://api.redgifs.com/v2/gifs/" + id + "/hd.m3u8"
}

// ---------------------------------------------------------------------------
// Reddit-hosted cached copy of RedGifs clips
//
// A second Redlib instance with RedGifs proxying disabled (the
// REDLIB_CACHED_INSTANCES env var) renders RedGifs posts as Reddit's own
// cached video (/vid/<id>/... or /packaged/...). That copy is silent but does
// not depend on RedGifs at all, so it is appended as a playback fallback.
// ---------------------------------------------------------------------------

var (
	redditCachedMu sync.RWMutex
	redditCached   = map[string]string{}

	redditCachedVidRe   = regexp.MustCompile(`^/(?:vid|hls)/([^/]+)/`)
	redditCachedVidIDRe = regexp.MustCompile(`^[A-Za-z0-9]+$`)
)

func getCachedInstances() []string {
	raw := strings.TrimSpace(os.Getenv("REDLIB_CACHED_INSTANCES"))
	if raw == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimRight(strings.TrimSpace(part), "/"); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func redditCachedPlayerURL(src string) string {
	src = strings.TrimSpace(src)
	if src == "" {
		return ""
	}
	if match := redditCachedVidRe.FindStringSubmatch(src); len(match) > 1 {
		// The CMAF mp4 needs Reddit's signature, the HLS playlist does not.
		return "https://v.redd.it/" + match[1] + "/HLSPlaylist.m3u8"
	}
	if strings.HasPrefix(src, "/packaged/") {
		// /packaged/<video-id>/<file>?… carries Reddit's short-lived signature,
		// while the HLS playlist for the same video id is unsigned and stable.
		rest := strings.TrimPrefix(src, "/packaged/")
		if slash := strings.Index(rest, "/"); slash > 0 {
			videoID := rest[:slash]
			if redditCachedVidIDRe.MatchString(videoID) {
				return "https://v.redd.it/" + videoID + "/HLSPlaylist.m3u8"
			}
		}
		return "https://packaged-media.redd.it/" + rest
	}
	return ""
}

// redditCacheKey keys fallback URLs by post id when the markup has one
// (listing pages) and by normalized title otherwise (single post pages, whose
// wrapper carries no id).
func redditCacheKey(id, title string) string {
	if id = strings.TrimSpace(id); id != "" {
		return "id:" + id
	}
	if title = strings.ToLower(strings.TrimSpace(title)); title != "" {
		return "title:" + title
	}
	return ""
}

func lookupRedditCached(key string) string {
	if key == "" {
		return ""
	}
	redditCachedMu.RLock()
	defer redditCachedMu.RUnlock()
	return redditCached[key]
}

func extractPostTitle(s *goquery.Selection) string {
	if h2 := s.Find("h2.post_title"); h2.Length() > 0 {
		return strings.TrimSpace(h2.Find("a").Not(".post_flair").First().Text())
	}
	if h1 := s.Find("h1.post_title"); h1.Length() > 0 {
		h1.Find(".post_flair, small").Remove()
		return strings.TrimSpace(h1.Text())
	}
	return ""
}

func fetchRedditCachedMap(instances []string, path, cookie string, client *http.Client) map[string]string {
	out := map[string]string{}
	for _, base := range instances {
		req, err := http.NewRequest(http.MethodGet, base+path, nil)
		if err != nil {
			continue
		}
		req.Header.Set("Cookie", cookie)
		req.Header.Set("Accept", "text/html")

		res, err := client.Do(req)
		if err != nil {
			log.Printf("Cached redlib %s failed: %v", base, err)
			continue
		}
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			res.Body.Close()
			log.Printf("Cached redlib %s failed: status %d", base, res.StatusCode)
			continue
		}
		doc, parseErr := goquery.NewDocumentFromReader(res.Body)
		res.Body.Close()
		if parseErr != nil {
			log.Printf("Cached redlib %s parse error: %v", base, parseErr)
			continue
		}

		doc.Find(".post").Each(func(_ int, s *goquery.Selection) {
			id, _ := s.Attr("id")
			key := redditCacheKey(id, extractPostTitle(s))
			if key == "" {
				return
			}
			if _, exists := out[key]; exists {
				return
			}
			s.Find(".post_media_content video").Each(func(_ int, v *goquery.Selection) {
				candidates := []string{}
				if vs, ok := v.Attr("src"); ok {
					candidates = append(candidates, vs)
				}
				v.Find("source").Each(func(_ int, src *goquery.Selection) {
					if ssrc, ok := src.Attr("src"); ok {
						candidates = append(candidates, ssrc)
					}
				})
				for _, candidate := range candidates {
					if u := redditCachedPlayerURL(candidate); u != "" {
						out[key] = u
						return
					}
				}
			})
		})
		if len(out) > 0 {
			break
		}
	}
	return out
}

func attachRedditCachedSources(posts []Post, instances []string, path, cookie string, client *http.Client) {
	if len(instances) == 0 {
		return
	}

	missing := false
	for _, p := range posts {
		if !p.needsRedditCache {
			continue
		}
		if key := redditCacheKey(p.ID, p.Title); key != "" && lookupRedditCached(key) == "" {
			missing = true
			break
		}
	}
	if missing {
		fresh := fetchRedditCachedMap(instances, path, cookie, client)
		if len(fresh) > 0 {
			redditCachedMu.Lock()
			for key, u := range fresh {
				redditCached[key] = u
			}
			redditCachedMu.Unlock()
		}
	}

	for i := range posts {
		p := &posts[i]
		if !p.needsRedditCache || len(p.Media) == 0 {
			continue
		}
		fallback := lookupRedditCached(redditCacheKey(p.ID, p.Title))
		if fallback == "" {
			continue
		}
		already := false
		for _, u := range p.Media[0].Srcs {
			if u == fallback {
				already = true
				break
			}
		}
		if !already {
			p.Media[0].Srcs = append(p.Media[0].Srcs, fallback)
		}
	}
}

// func resolveAbs(base *url.URL, ref string) string {
// 	ref = strings.TrimSpace(ref)
// 	if ref == "" {
// 		return ""
// 	}
//
// 	if strings.HasPrefix(ref, "/preview/") ||
// 		strings.HasPrefix(ref, "/img/") ||
// 		strings.HasPrefix(ref, "/hls/") {
// 		return transformMediaURL(ref)
// 	}
//
// 	u, err := url.Parse(ref)
// 	if err != nil {
// 		return ref
// 	}
// 	return base.ResolveReference(u).String()
// }

// getRedlibInstances returns the list of Redlib instances to scrape, in order
// of preference. Configured via the REDLIB_INSTANCES env var as a
// comma-separated list. The self-hosted instance is the default.
func getRedlibInstances() []string {
	raw := strings.TrimSpace(os.Getenv("REDLIB_INSTANCES"))
	if raw == "" {
		raw = "http://localhost:28080"
	}

	var instances []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimRight(strings.TrimSpace(part), "/"); trimmed != "" {
			instances = append(instances, trimmed)
		}
	}
	return instances
}

func main() {
	cookie := "front_page=default; blur_spoiler=off; show_nsfw=on; blur_nsfw=off; use_hls=on; hide_sidebar_and_summary=on; hide_score=on; hide_awards=on; video_quality=best"
	instances := getRedlibInstances()
	cachedInstances := getCachedInstances()

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		if strings.HasSuffix(r.URL.Path, ".css") || strings.HasSuffix(r.URL.Path, ".js") {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		path := r.URL.Path
		if r.URL.RawQuery != "" {
			path += "?" + r.URL.RawQuery
		}

		client := &http.Client{
			Timeout: 10 * time.Second,
		}

		var res *http.Response
		var err error
		var lastErr error
		var base_url string

		for _, baseURL := range instances {
			if baseURL == "" {
				continue
			}
			fetch_url := baseURL + path
			log.Printf("Trying: %s\n", fetch_url)
			req, err := http.NewRequest("GET", fetch_url, nil)
			if err != nil {
				log.Printf("Failed to create request for %s: %v\n", baseURL, err)
				lastErr = err
				continue
			}

			req.Header.Set("Cookie", cookie)
			// req.Header.Set("User-Agent", "curl/8.11.1")
			req.Header.Set("Accept", "text/html")

			res, err = client.Do(req)
			if err != nil {
				log.Printf("Failed %s: %v\n", baseURL, err)
				lastErr = err
				continue
			}

			if res.StatusCode >= 200 && res.StatusCode < 300 {
				base_url = baseURL
				log.Printf("Success with: %s\n", baseURL)
				break
			}

			res.Body.Close()
			lastErr = fmt.Errorf("status code %d", res.StatusCode)
			log.Printf("Failed %s: status %d\n", baseURL, res.StatusCode)
		}

		// If all instances failed
		if res == nil || (res.StatusCode < 200 || res.StatusCode >= 300) {
			http.Error(w, "All instances failed: "+lastErr.Error(), http.StatusServiceUnavailable)
			return
		}
		defer res.Body.Close()

		doc, err := goquery.NewDocumentFromReader(res.Body)
		if err != nil {
			http.Error(w, "Failed to parse HTML: "+err.Error(), http.StatusInternalServerError)
			return
		}

		// base, err := url.Parse(base_url)
		// if err != nil {
		// 	http.Error(w, "bad base url: "+err.Error(), http.StatusInternalServerError)
		// 	return
		// }
		posts := make([]Post, 0, 25)

		doc.Find(".post").Each(func(i int, s *goquery.Selection) {
			var p Post
			needsRedditCache := false

			s.Find(".post_media_content").Each(func(_ int, m *goquery.Selection) {
				// case: video element(s)
				m.Find("video").Each(func(_ int, v *goquery.Selection) {
					var media Media
					media.Kind = "video"
					if poster, ok := v.Attr("poster"); ok && strings.TrimSpace(poster) != "" {
						media.Poster = transformMediaURL(poster)
					}
					if vs, ok := v.Attr("src"); ok && strings.TrimSpace(vs) != "" {
						if strings.HasPrefix(strings.TrimSpace(vs), "/redgifs/") {
							needsRedditCache = true
						}
						media.Srcs = append(media.Srcs, transformMediaURL(vs))
					}
					v.Find("source").Each(func(_ int, src *goquery.Selection) {
						if ssrc, ok := src.Attr("src"); ok && strings.TrimSpace(ssrc) != "" {
							if strings.HasPrefix(strings.TrimSpace(ssrc), "/redgifs/") {
								needsRedditCache = true
							}
							media.Srcs = append(media.Srcs, transformMediaURL(ssrc))
						}
					})
					// if a := v.Find("a"); a.Length() > 0 {
					// 	if ah, ok := a.Attr("href"); ok {
					// 		media.Href = resolveAbs(base, ah)
					// 	}
					// }
					// dedupe srcs
					seen := map[string]bool{}
					uniq := []string{}
					for _, u := range media.Srcs {
						if u == "" || seen[u] {
							continue
						}
						seen[u] = true
						uniq = append(uniq, u)
					}
					media.Srcs = uniq
					p.Media = append(p.Media, media)
				})

				// case: image wrapped in anchor <a class="post_media_image">
				m.Find("a.post_media_image").Each(func(_ int, a *goquery.Selection) {
					var media Media
					media.Kind = "image"
					// if ah, ok := a.Attr("href"); ok {
					// 	media.Href = resolveAbs(base, ah)
					// }
					// svg image element: <svg> <image href="...">
					if imgHref, ok := a.Find("svg image").Attr("href"); ok && strings.TrimSpace(imgHref) != "" {
						media.Srcs = append(media.Srcs, transformMediaURL(imgHref))
					}
					// fallback desc > img src
					if imgSrc, ok := a.Find("desc img").Attr("src"); ok && strings.TrimSpace(imgSrc) != "" {
						media.Srcs = append(media.Srcs, transformMediaURL(imgSrc))
					}
					// also look for any img inside
					if imgSrc2, ok := a.Find("img").Attr("src"); ok && strings.TrimSpace(imgSrc2) != "" {
						media.Srcs = append(media.Srcs, transformMediaURL(imgSrc2))
					}

					// dedupe and append if any srcs found
					seen := map[string]bool{}
					uniq := []string{}
					for _, u := range media.Srcs {
						if u == "" || seen[u] {
							continue
						}
						seen[u] = true
						uniq = append(uniq, u)
					}
					media.Srcs = uniq
					if len(media.Srcs) > 0 {
						p.Media = append(p.Media, media)
					}
				})
			})

			thumb := s.Find("a.post_thumbnail")
			if thumb.Length() > 0 && strings.TrimSpace(thumb.Find("span").Text()) == "gallery" {
				galleryHref, ok := thumb.Attr("href")
				if !ok {
					// No gallery href, skip
					return
				}
				galleryURL := base_url + galleryHref

				fmt.Printf("Fetching gallery page: %s\n", galleryURL)
				req, err := http.NewRequest("GET", galleryURL, nil)
				if err != nil {
					fmt.Print("Failed to create gallery request: " + err.Error() + "\n")
					return
				}
				req.Header.Set("Cookie", cookie) // <-- set the cookie here
				req.Header.Set("Accept", "text/html")

				client := &http.Client{}
				resp, err := client.Do(req)
				if err != nil {
					fmt.Print("Failed to fetch gallery page: " + err.Error() + "\n")
					return
				}
				defer resp.Body.Close()

				galleryDoc, err := goquery.NewDocumentFromReader(resp.Body)
				if err != nil {
					fmt.Print("Failed to parse gallery HTML: " + err.Error() + "\n")
					return
				}

				galleryDoc.Find("div.gallery figure img").Each(func(i int, a *goquery.Selection) {
					if href, ok := a.Attr("src"); ok {
						mediaURL := transformMediaURL(href)
						p.Media = append(p.Media, Media{
							Kind: "image", // or "gif" if you want to check extension
							Srcs: []string{mediaURL},
						})
					}
				})
			}

			if len(p.Media) == 0 {
				return
			}

			if id, ok := s.Attr("id"); ok {
				p.ID = id
			}

			// subreddit (text + href)
			if sub := s.Find(".post_subreddit"); sub.Length() > 0 {
				p.Subreddit = strings.TrimSpace(sub.Text())
				if href, ok := sub.Attr("href"); ok {
					p.SubredditHref = href
				}
			}

			// author
			if au := s.Find(".post_author"); au.Length() > 0 {
				p.Author = strings.TrimSpace(au.Text())
				if href, ok := au.Attr("href"); ok {
					p.AuthorHref = href
				}
			}

			// title: choose the title link but skip the flair link (.post_flair).
			// Single post pages use h1.post_title with plain text instead of h2.
			p.Title = extractPostTitle(s)
			if href, ok := s.Find("h2.post_title a").Not(".post_flair").First().Attr("href"); ok {
				p.TitleHref = href
			}

			p.needsRedditCache = needsRedditCache
			posts = append(posts, p)
		})

		attachRedditCachedSources(posts, cachedInstances, path, cookie, client)

		var page PageLinks
		doc.Find("main footer a").Each(func(_ int, a *goquery.Selection) {
			if key, ok := a.Attr("accesskey"); ok {
				href, _ := a.Attr("href")
				vals, err := url.ParseQuery(strings.TrimPrefix(href, "?"))
				if err != nil {
					return
				}
				switch key {
				case "N":
					page.Next = vals.Get("after")
				case "P":
					page.Prev = vals.Get("before")
				}
			}
		})

		response := struct {
			Posts     []Post    `json:"posts"`
			PageLinks PageLinks `json:"page_links"`
		}{
			Posts:     posts,
			PageLinks: page,
		}

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if err := json.NewEncoder(w).Encode(response); err != nil {
			log.Printf("encode error: %v", err)
		}
	})

	fmt.Printf("Server is running on port %v\n", os.Getenv("PORT"))
	log.Fatal(http.ListenAndServe(":"+os.Getenv("PORT"), nil))
}
