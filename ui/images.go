package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
)

// ImageInfo represents a Docker image with usage classification
type ImageInfo struct {
	ID         string   `json:"id"`
	RepoTags   []string `json:"repoTags"`
	Size       int64    `json:"size"`
	Created    int64    `json:"created"`
	Containers int      `json:"containers"` // number of containers using this image
	Status     string   `json:"status"`     // "in-use", "unused", "dangling"
	// Keep is set on an unused image that cleanup leaves alone, with the
	// reason in plain words.
	Keep string `json:"keep,omitempty"`

	fullID string
}

// validKeepPatterns checks CLEANUP_KEEP: image name patterns separated by
// spaces or commas.
var validKeepPatterns = regexp.MustCompile(`^[A-Za-z0-9._/:@*?,\s-]*$`)

// keepPatterns splits CLEANUP_KEEP into patterns.
func keepPatterns(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' })
}

// matchKeep reports whether an image tag such as ghcr.io/me/app:dev
// matches a pattern. * matches anything (also /), ? one character. A
// pattern without a tag matches every tag. The pattern is tried against
// the full name and against the name without registry and owner, so
// "app:dev" and "*:dev" both match ghcr.io/me/app:dev.
func matchKeep(pattern, tag string) bool {
	if pattern == "" {
		return false
	}
	if !strings.Contains(pattern[strings.LastIndex(pattern, "/")+1:], ":") {
		pattern += ":*"
	}
	var b strings.Builder
	b.WriteString("(?i)^")
	for _, r := range pattern {
		switch r {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return false
	}
	if re.MatchString(tag) {
		return true
	}
	if i := strings.LastIndex(tag, "/"); i >= 0 {
		return re.MatchString(tag[i+1:])
	}
	return false
}

// cleanupRules decides which unused images cleanup leaves alone.
type cleanupRules struct {
	minAge   time.Duration
	patterns []string
	now      time.Time
}

func rulesFromConfig(cfg *ConfigData) cleanupRules {
	r := cleanupRules{now: time.Now(), minAge: 3 * 24 * time.Hour}
	if cfg != nil {
		if n, err := strconv.Atoi(cfg.CleanupMinAgeDays); err == nil && n >= 0 {
			r.minAge = time.Duration(n) * 24 * time.Hour
		}
		r.patterns = keepPatterns(cfg.CleanupKeep)
	}
	return r
}

// keepReason returns why an unused image is kept, or "" when cleanup may
// remove it.
func (r cleanupRules) keepReason(tags, digests []string, labels map[string]string, created int64) string {
	for _, t := range tags {
		for _, p := range r.patterns {
			if matchKeep(p, t) {
				return "on the keep list (" + p + ")"
			}
		}
	}
	if labels["constat.keep"] == "true" {
		return "label constat.keep=true"
	}
	if len(digests) == 0 {
		return "built on this server, cannot be pulled again"
	}
	if r.minAge > 0 && r.now.Sub(time.Unix(created, 0)) < r.minAge {
		days := int(r.minAge.Hours() / 24)
		return fmt.Sprintf("newer than %d day%s", days, map[bool]string{true: "", false: "s"}[days == 1])
	}
	return ""
}

// listImages returns all local images classified by usage status
func (app *App) listImages(ctx context.Context) ([]ImageInfo, error) {
	cfg, _ := ReadConfig(configPath)
	return app.listImagesWith(ctx, rulesFromConfig(cfg))
}

func (app *App) listImagesWith(ctx context.Context, rules cleanupRules) ([]ImageInfo, error) {
	// Get all images
	imgs, err := app.docker.ImageList(ctx, image.ListOptions{All: false})
	if err != nil {
		return nil, fmt.Errorf("image list: %w", err)
	}

	// Get all containers (running + stopped) to determine which images are in use
	containers, err := app.docker.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("container list: %w", err)
	}

	// Build set of image IDs referenced by containers
	usedImageIDs := make(map[string]int) // imageID -> container count
	for _, c := range containers {
		usedImageIDs[c.ImageID]++
	}

	var result []ImageInfo
	for _, img := range imgs {
		id := img.ID
		if strings.HasPrefix(id, "sha256:") {
			id = id[7:]
		}
		if len(id) > 12 {
			id = id[:12]
		}

		tags := img.RepoTags
		if tags == nil {
			tags = []string{}
		}

		// Classify
		status := "unused"
		containerCount := 0
		if count, ok := usedImageIDs[img.ID]; ok {
			status = "in-use"
			containerCount = count
		}
		// Dangling: no tags (or only <none>:<none>)
		if len(img.RepoTags) == 0 || (len(img.RepoTags) == 1 && img.RepoTags[0] == "<none>:<none>") {
			if status != "in-use" {
				status = "dangling"
			}
			tags = []string{"<none>"}
		}

		info := ImageInfo{
			ID:         id,
			RepoTags:   tags,
			Size:       img.Size,
			Created:    img.Created,
			Containers: containerCount,
			Status:     status,
			fullID:     img.ID,
		}
		if status == "unused" {
			info.Keep = rules.keepReason(img.RepoTags, img.RepoDigests, img.Labels, img.Created)
		}
		result = append(result, info)
	}

	// Sort: dangling first, then unused, then in-use. Within each group, by created desc.
	statusOrder := map[string]int{"dangling": 0, "unused": 1, "in-use": 2}
	sort.Slice(result, func(i, j int) bool {
		si, sj := statusOrder[result[i].Status], statusOrder[result[j].Status]
		if si != sj {
			return si < sj
		}
		return result[i].Created > result[j].Created
	})

	return result, nil
}

// handleListImages returns all local images with classification
func (app *App) handleListImages(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	images, err := app.listImages(ctx)
	if err != nil {
		writeError(w, 500, "Failed to list images")
		log.Printf("Error listing images: %v", err)
		return
	}

	// Summary
	var totalSize, reclaimableSize int64
	var inUse, unused, dangling, kept int
	for _, img := range images {
		totalSize += img.Size
		switch img.Status {
		case "in-use":
			inUse++
		case "unused":
			unused++
			if img.Keep != "" {
				kept++
				continue
			}
			reclaimableSize += img.Size
		case "dangling":
			dangling++
			reclaimableSize += img.Size
		}
	}

	writeJSON(w, map[string]interface{}{
		"images":          images,
		"totalSize":       totalSize,
		"reclaimableSize": reclaimableSize,
		"inUse":           inUse,
		"unused":          unused,
		"dangling":        dangling,
		"kept":            kept,
	})
}

// handleRemoveImage removes a single image by ID
func (app *App) handleRemoveImage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validContainerID.MatchString(id) {
		writeError(w, 400, "Invalid image ID")
		return
	}
	if !app.imageWork.TryLock() {
		writeError(w, 409, "A container is being updated or images are being cleaned up. Try again when that is done")
		return
	}
	defer app.imageWork.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	_, err := app.docker.ImageRemove(ctx, id, image.RemoveOptions{
		Force:         false,
		PruneChildren: true,
	})
	if err != nil {
		writeError(w, 500, fmt.Sprintf("Failed to remove image: %v", err))
		return
	}

	log.Printf("Removed image: %s", id)
	writeJSON(w, map[string]string{"status": "removed"})
}

// handlePruneImages removes dangling-only or all unused images
func (app *App) handlePruneImages(w http.ResponseWriter, r *http.Request) {
	if !app.imageWork.TryLock() {
		writeError(w, 409, "A container is being updated or images are being cleaned up. Try again when that is done")
		return
	}
	defer app.imageWork.Unlock()

	mode := r.URL.Query().Get("mode")
	if mode != "dangling" {
		mode = "all"
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	pruneFilters := filters.NewArgs()
	pruneFilters.Add("dangling", "true")
	report, err := app.docker.ImagesPrune(ctx, pruneFilters)
	if err != nil {
		writeError(w, 500, fmt.Sprintf("Failed to prune images: %v", err))
		return
	}
	count := len(report.ImagesDeleted)
	reclaimed := int64(report.SpaceReclaimed)
	if mode == "all" {
		// Tagged unused images one by one, so the keep rules apply.
		res, err := app.removeUnusedImages(ctx, false)
		count += res.removed
		reclaimed += res.bytes
		if err != nil && res.removed == 0 {
			writeError(w, 500, fmt.Sprintf("Failed to remove unused images: %v", err))
			return
		}
	}
	label := "orphan"
	if mode == "all" {
		label = "unused"
	}
	log.Printf("Pruned %d %s images, reclaimed %d bytes", count, label, reclaimed)

	if count > 0 {
		go sendDiscordMaintenance("Image Cleanup", fmt.Sprintf("Removed %d %s images, reclaimed %s", count, label, formatBytesGo(reclaimed)), 0x3fb950)
		go sendGotifyMaintenance("Image Cleanup", fmt.Sprintf("Removed %d %s images, reclaimed %s", count, label, formatBytesGo(reclaimed)))
	}

	writeJSON(w, map[string]interface{}{
		"deleted":        count,
		"spaceReclaimed": reclaimed,
	})
}

// handleImageCleanupStatus returns the last scheduled cleanup result
func (app *App) handleImageCleanupStatus(w http.ResponseWriter, r *http.Request) {
	if app.imageCleaner == nil {
		writeJSON(w, map[string]interface{}{"lastRun": nil})
		return
	}
	result := app.imageCleaner.GetLastResult()
	writeJSON(w, map[string]interface{}{"lastRun": result})
}

type unusedRemoval struct {
	found, removed, kept int
	bytes                int64
}

// removeUnusedImages removes tagged images no container uses, except the
// ones the keep rules protect. With dryRun it only counts. Each tag is
// removed separately: removing by ID fails for an image with several
// tags, and the last tag removed deletes the image.
func (app *App) removeUnusedImages(ctx context.Context, dryRun bool) (unusedRemoval, error) {
	var res unusedRemoval
	images, err := app.listImages(ctx)
	if err != nil {
		return res, err
	}
	var firstErr error
	for _, img := range images {
		if img.Status != "unused" {
			continue
		}
		if img.Keep != "" {
			res.kept++
			continue
		}
		res.found++
		if dryRun {
			res.bytes += img.Size
			continue
		}
		refs := img.RepoTags
		if len(refs) == 0 || refs[0] == "<none>" {
			refs = []string{img.fullID}
		}
		ok := true
		for _, ref := range refs {
			if _, err := app.docker.ImageRemove(ctx, ref, image.RemoveOptions{PruneChildren: true}); err != nil {
				ok = false
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %w", ref, err)
				}
				log.Printf("Cleanup: could not remove %s: %v", ref, err)
				break
			}
		}
		if ok {
			res.removed++
			res.bytes += img.Size
		}
	}
	return res, firstErr
}
