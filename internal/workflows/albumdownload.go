// Package workflows: album-download workflow. Downloads every (optionally
// filtered) asset in one album to a local folder, either as a one-shot bulk
// download or, with --sync, as an ongoing mirror that also detects changes
// and removes local files for assets that left the album. See
// DownloadAlbum, PlanAlbumSync and ApplyAlbumSync.
package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/dhcgn/immich-admin-cli/internal/client"
	"github.com/dhcgn/immich-admin-cli/internal/immichapi"
)

// ManifestFileName is the hidden per-target-directory state file written by
// --sync mode (see Manifest). It never appears among the downloaded media
// files, and no other command reads or writes it.
const ManifestFileName = ".immich-sync.json"

// legacyManifestFileName is the pre-watch filename. LoadManifest falls back
// to it when the new file is missing and SaveManifest migrates forward.
const legacyManifestFileName = ".immich-album-sync.json"

const manifestVersion = 1

// Sync source kinds for Manifest.SourceKind.
const (
	SourceKindAlbum = "album"
	SourceKindTag   = "tag"
)

// DownloadSize selects the media variant fetched for one asset. It mirrors
// the CLI's --size values: "original" downloads the real file via
// GET /assets/{id}/original, while fullsize, preview, and thumbnail are the
// AssetMediaSize values accepted by GET /assets/{id}/thumbnail.
type DownloadSize string

const (
	DownloadSizeOriginal  DownloadSize = "original"
	DownloadSizeFullsize  DownloadSize = "fullsize"
	DownloadSizePreview   DownloadSize = "preview"
	DownloadSizeThumbnail DownloadSize = "thumbnail"
)

// Manifest tracks, for one target directory, the album/tag and files
// SyncAlbum/ApplyAlbumSync downloaded there, so later runs can detect
// changes (re-download) and removals (delete locally) — and, just as
// importantly, so files not tracked here (anything the user placed in the
// folder themselves, or files from an unrelated source) are never touched.
type Manifest struct {
	Version   int    `json:"version"`
	AlbumID   string `json:"albumId,omitempty"`
	AlbumName string `json:"albumName,omitempty"`
	// SourceKind is "album" or "tag". Empty means a legacy album manifest
	// (written before tag sources existed); see normalizedSource.
	SourceKind string       `json:"sourceKind,omitempty"`
	SourceID   string       `json:"sourceId,omitempty"`
	SourceName string       `json:"sourceName,omitempty"`
	Size       DownloadSize `json:"size"`
	// Resize, ResizeVideoPreset, and TimestampPrefix record whether this
	// target directory was built with --resize / --resize-video-preset /
	// --timestamp-prefix, mirroring the Size guard: all change the local
	// file's identity (format/name) entirely, so a later --sync run with a
	// different setting is refused rather than silently mixing conventions
	// in one folder (see PlanAlbumSync).
	Resize bool `json:"resize"`
	// ResizeVideoPreset is "" when --resize-video-preset was not used, or
	// the preset name otherwise.
	ResizeVideoPreset string `json:"resizeVideoPreset,omitempty"`
	TimestampPrefix   bool   `json:"timestampPrefix"`
	// Assets is keyed by asset ID (string form of openapi_types.UUID).
	Assets map[string]ManifestAsset `json:"assets"`
}

// normalizedSource returns the canonical (kind, id, name) triple,
// migrating legacy album-only manifests (AlbumID set, SourceKind empty).
func (m Manifest) normalizedSource() (kind, id, name string) {
	if m.SourceKind != "" {
		return m.SourceKind, m.SourceID, m.SourceName
	}
	if m.AlbumID != "" {
		return SourceKindAlbum, m.AlbumID, m.AlbumName
	}
	return "", "", ""
}

// stampSource sets both the new Source* fields and the legacy Album*
// fields (for album sources, so old readers still see them).
func (m *Manifest) stampSource(kind, id, name string) {
	m.SourceKind, m.SourceID, m.SourceName = kind, id, name
	if kind == SourceKindAlbum {
		m.AlbumID, m.AlbumName = id, name
	}
}

// ManifestAsset is one asset SyncAlbum is tracking in a target directory.
type ManifestAsset struct {
	// FileName is the file's name (no directory) inside the target
	// directory, already including whatever extension was assigned at
	// download time (see AssignLocalNames and ExtensionForContentType).
	FileName string `json:"fileName"`
	// Checksum is the *original* asset's checksum (base64 SHA1) at the time
	// it was last downloaded, used for change detection even in
	// non-original --size modes: Immich exposes no separate checksum for
	// the fullsize/preview/thumbnail variants, and each is derived
	// deterministically from the original, so an unchanged original
	// checksum is treated as "nothing to refresh". A metadata-only edit
	// that doesn't change the original file's bytes (e.g. a pure EXIF
	// rotation) will therefore not trigger a re-download — a known,
	// documented limitation.
	Checksum string `json:"checksum"`
	Type     string `json:"type"`
}

// DownloadAlbumOptions controls both DownloadAlbum (plain) and
// PlanAlbumSync/ApplyAlbumSync (--sync).
type DownloadAlbumOptions struct {
	// Size selects the media variant: DownloadSizeOriginal,
	// DownloadSizeFullsize, DownloadSizePreview, or DownloadSizeThumbnail
	// (the command layer rejects any other value before it reaches this
	// package).
	Size DownloadSize
	// IgnoreVideos drops every AssetTypeEnum VIDEO asset before planning or
	// downloading anything.
	IgnoreVideos bool
	// Resize, when Enabled, re-encodes every downloaded file to JPEG via
	// ImageMagick, optionally resizing it (see ResizeOptions).
	Resize ResizeOptions
	// ResizeVideo, when Enabled, re-encodes every downloaded VIDEO asset
	// (--size original only) to MP4 via ffmpeg, per its Preset (see
	// ResizeVideoOptions).
	ResizeVideo ResizeVideoOptions
	// TimestampPrefix prefixes each local file name with the asset's
	// capture date/time ("yyyy-MM-dd_HH_mm_ss", from LocalDateTime) so a
	// plain directory listing sorts chronologically.
	TimestampPrefix bool
	// DryRun previews the planned actions without downloading, deleting, or
	// writing the manifest.
	DryRun bool
	// Quiet disables per-file byte progress bars on stderr
	// (--json implies quiet at the command layer).
	Quiet bool
}

// DefaultResizeQuality is the JPEG quality used by --resize when
// --resize-quality is not explicitly set.
const DefaultResizeQuality = 85

// ResizeOptions controls the optional ImageMagick post-processing step:
// every downloaded file (original, or a fullsize/preview/thumbnail
// variant) is re-encoded to JPEG, optionally resized to fit within
// Width/Height. It is a deliberate, documented exception to "always
// original format" for cases where local disk/transfer size matters more
// than preserving the exact source format.
type ResizeOptions struct {
	// Enabled turns the feature on. When false, every other field is
	// ignored and downloaded files keep their natural format.
	Enabled bool
	// Width and Height are the target bounding box in pixels; 0 means
	// unconstrained on that axis. ImageMagick's default -resize geometry
	// (WxH) fits the image within the box preserving aspect ratio; giving
	// only one of the two scales by that axis alone.
	Width, Height int
	// Quality is the JPEG quality (1-100). Zero is normalized to
	// DefaultResizeQuality by BuildImageMagickArgs.
	Quality int
	// ExecutablePath is the resolved ImageMagick binary ("magick" for v7+,
	// or the legacy "convert") — see ResolveImageMagickPath. Resolved once
	// by the command layer before a batch starts (fail fast), not by this
	// package.
	ExecutablePath string
}

// ResolveImageMagickPath returns the ImageMagick executable to invoke:
// explicit (from the config file's tools.imagemagick_path, or the
// IMMICH_IMAGEMAGICK_PATH env var — see internal/config) if non-empty,
// otherwise the first of "magick" (ImageMagick v7+, preferred) or "convert"
// (legacy v6) found on PATH. Meant to be called once before a download
// batch starts, so a missing tool fails fast rather than partway through.
func ResolveImageMagickPath(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	for _, name := range []string{"magick", "convert"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("ImageMagick executable not found: set tools.imagemagick_path in the config file (or the IMMICH_IMAGEMAGICK_PATH env var), or install ImageMagick so 'magick' or 'convert' is on PATH")
}

// resizeGeometry returns the ImageMagick -resize geometry string for
// width/height (see ResizeOptions.Width/Height), or "" if both are zero
// (meaning: re-encode/quality-adjust only, no resize).
func resizeGeometry(width, height int) string {
	switch {
	case width > 0 && height > 0:
		return fmt.Sprintf("%dx%d", width, height)
	case width > 0:
		return fmt.Sprintf("%dx", width)
	case height > 0:
		return fmt.Sprintf("x%d", height)
	default:
		return ""
	}
}

// BuildImageMagickArgs returns the CLI arguments (excluding the executable
// itself) to convert srcPath into dstPath as a JPEG per opts. Pure (no
// exec), so the exact geometry/quality construction is directly
// unit-testable. Works identically whether the resolved executable is the
// modern "magick" or the legacy "convert" — both accept
// "<input> [-resize GEOM] -quality Q <output>".
func BuildImageMagickArgs(srcPath, dstPath string, opts ResizeOptions) []string {
	args := []string{srcPath}
	if geometry := resizeGeometry(opts.Width, opts.Height); geometry != "" {
		args = append(args, "-resize", geometry)
	}
	quality := opts.Quality
	if quality <= 0 {
		quality = DefaultResizeQuality
	}
	args = append(args, "-quality", strconv.Itoa(quality), dstPath)
	return args
}

// RunImageMagickResize invokes opts.ExecutablePath to convert srcPath to
// dstPath (always JPEG) per opts. Stderr is captured and included in the
// error on failure for diagnosis.
func RunImageMagickResize(ctx context.Context, srcPath, dstPath string, opts ResizeOptions) error {
	args := BuildImageMagickArgs(srcPath, dstPath, opts)
	cmd := exec.CommandContext(ctx, opts.ExecutablePath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("running %s %s: %w: %s", opts.ExecutablePath, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// ResizeVideoPreset1080pWebFriendly re-encodes a video to H.264/AAC MP4
// scaled to fit 1080p height, tuned for broad web-player compatibility
// (yuv420p, faststart for progressive playback) at a moderate size/quality
// tradeoff (CRF 22, "medium" preset).
const ResizeVideoPreset1080pWebFriendly = "1080p-web-friendly"

// ValidResizeVideoPresets lists every accepted --resize-video-preset value,
// used both for command-line validation and its help text.
var ValidResizeVideoPresets = []string{ResizeVideoPreset1080pWebFriendly}

// ResizeVideoOptions controls the optional ffmpeg re-encoding step applied
// to VIDEO assets downloaded with --size original (see shouldResizeVideo —
// the fullsize/preview/thumbnail variants are always a static image, never
// a video stream, so this never applies to those --size values).
type ResizeVideoOptions struct {
	// Enabled turns the feature on. When false, Preset/ExecutablePath are
	// ignored and downloaded videos keep their natural format.
	Enabled bool
	// Preset selects the ffmpeg encode recipe; must be one of
	// ValidResizeVideoPresets.
	Preset string
	// ExecutablePath is the resolved ffmpeg binary — see ResolveFFmpegPath.
	// Resolved once by the command layer before a batch starts (fail
	// fast), not by this package.
	ExecutablePath string
}

// resizeVideoPresetOf returns rv.Preset if rv.Enabled, or "" otherwise — the
// canonical form stored in Manifest.ResizeVideoPreset and compared against
// by PlanAlbumSync, so a manifest built without --resize-video-preset (""
// preset) is distinguished from one built with any specific preset.
func resizeVideoPresetOf(rv ResizeVideoOptions) string {
	if !rv.Enabled {
		return ""
	}
	return rv.Preset
}

// ResolveFFmpegPath returns the ffmpeg executable to invoke: explicit (from
// the config file's tools.ffmpeg_path, or the IMMICH_FFMPEG_PATH env var —
// see internal/config) if non-empty, otherwise "ffmpeg" found on PATH.
// Meant to be called once before a download batch starts, so a missing
// tool fails fast rather than partway through.
func ResolveFFmpegPath(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("ffmpeg executable not found: set tools.ffmpeg_path in the config file (or the IMMICH_FFMPEG_PATH env var), or install ffmpeg so it's on PATH")
}

// BuildFFmpegArgs returns the CLI arguments (excluding the executable
// itself) to re-encode srcPath into dstPath per preset. Pure (no exec), so
// the exact argument construction is directly unit-testable. -y (overwrite
// without prompting) and -nostdin (never wait on keyboard input) are always
// included since ffmpeg runs non-interactively here.
func BuildFFmpegArgs(srcPath, dstPath, preset string) ([]string, error) {
	switch preset {
	case ResizeVideoPreset1080pWebFriendly:
		return []string{
			"-y", "-nostdin", "-hide_banner", "-loglevel", "error",
			"-i", srcPath,
			"-vf", "scale=-2:1080",
			"-c:v", "libx264", "-preset", "medium", "-crf", "22",
			"-pix_fmt", "yuv420p",
			"-c:a", "aac", "-b:a", "128k",
			"-movflags", "+faststart",
			dstPath,
		}, nil
	default:
		return nil, fmt.Errorf("unknown --resize-video-preset %q (valid: %s)", preset, strings.Join(ValidResizeVideoPresets, ", "))
	}
}

// RunFFmpegResize invokes opts.ExecutablePath to re-encode srcPath to
// dstPath (always MP4) per opts.Preset. Stderr is captured (ffmpeg's own
// progress/log output, quieted to errors only by -loglevel error in
// BuildFFmpegArgs) and included in the error on failure for diagnosis.
func RunFFmpegResize(ctx context.Context, srcPath, dstPath string, opts ResizeVideoOptions) error {
	args, err := BuildFFmpegArgs(srcPath, dstPath, opts.Preset)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, opts.ExecutablePath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("running %s %s: %w: %s", opts.ExecutablePath, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// FilterOutVideos returns the assets whose Type is not VIDEO, preserving
// order. Pure (no network) so it is unit-testable in isolation.
func FilterOutVideos(assets []immichapi.AssetResponseDto) []immichapi.AssetResponseDto {
	out := make([]immichapi.AssetResponseDto, 0, len(assets))
	for _, a := range assets {
		if a.Type != immichapi.VIDEO {
			out = append(out, a)
		}
	}
	return out
}

// timestampPrefixLayout is the Go reference-time layout for --timestamp-prefix,
// equivalent to the sortable "yyyy-MM-dd_HH_mm_ss" pattern.
const timestampPrefixLayout = "2006-01-02_15_04_05"

// AssignLocalNames computes a collision-safe local base file name (without
// extension) for every asset, derived from OriginalFileName and, if
// timestampPrefix, prefixed with the asset's capture date/time
// (LocalDateTime, formatted as timestampPrefixLayout) so a plain directory
// listing sorts chronologically. Immich allows duplicate original file
// names within one album (and a timestamp prefix does not fully rule out
// collisions either, e.g. burst shots within the same second); when two or
// more assets end up with the same final base name (case-insensitively),
// every colliding entry gets a short suffix built from its own asset ID
// appended, so the mapping is deterministic across runs regardless of slice
// order (assets are sorted by ID first).
func AssignLocalNames(assets []immichapi.AssetResponseDto, timestampPrefix bool) map[string]string {
	sorted := make([]immichapi.AssetResponseDto, len(assets))
	copy(sorted, assets)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Id.String() < sorted[j].Id.String() })

	localBase := func(a immichapi.AssetResponseDto) string {
		base := baseNameOf(a.OriginalFileName)
		if timestampPrefix {
			base = a.LocalDateTime.Format(timestampPrefixLayout) + "_" + base
		}
		return base
	}

	counts := map[string]int{}
	for _, a := range sorted {
		counts[strings.ToLower(localBase(a))]++
	}

	names := make(map[string]string, len(sorted))
	for _, a := range sorted {
		base := localBase(a)
		if counts[strings.ToLower(base)] > 1 {
			id := a.Id.String()
			suffix := id
			if len(id) > 8 {
				suffix = id[len(id)-8:]
			}
			base = base + "-" + suffix
		}
		names[a.Id.String()] = base
	}
	return names
}

// baseNameOf strips the extension from an original file name.
func baseNameOf(fileName string) string {
	return strings.TrimSuffix(fileName, filepath.Ext(fileName))
}

// LoadManifest reads ManifestFileName from targetDir, falling back to the
// legacy album filename. A missing file is not an error: it returns a
// zero-value Manifest (with an initialized Assets map) and existed=false,
// the normal state for a brand-new target directory or the first ever
// --sync run against it.
func LoadManifest(targetDir string) (m Manifest, existed bool, err error) {
	path := filepath.Join(targetDir, ManifestFileName)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		legacy := filepath.Join(targetDir, legacyManifestFileName)
		data, err = os.ReadFile(legacy)
		if errors.Is(err, os.ErrNotExist) {
			return Manifest{Assets: map[string]ManifestAsset{}}, false, nil
		}
		path = legacy
	}
	if err != nil {
		return Manifest{}, false, fmt.Errorf("reading manifest %q: %w", path, err)
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, false, fmt.Errorf("parsing manifest %q: %w", path, err)
	}
	if m.Assets == nil {
		m.Assets = map[string]ManifestAsset{}
	}
	if m.SourceKind == "" && m.AlbumID != "" {
		m.SourceKind, m.SourceID, m.SourceName = SourceKindAlbum, m.AlbumID, m.AlbumName
	}
	return m, true, nil
}

// SaveManifest writes m to ManifestFileName inside targetDir, overwriting
// any existing manifest. The write is atomic (temp file + rename) so a
// process interrupted mid-write (e.g. Ctrl+C, crash, power loss) can never
// leave a corrupt, half-written manifest on disk — see ApplyAlbumSync,
// which calls this after every single asset so interrupting a long sync
// never loses more than the one in-flight item's progress.
func SaveManifest(targetDir string, m Manifest) error {
	m.Version = manifestVersion
	if m.SourceKind != "" && m.SourceID != "" && m.SourceKind == SourceKindAlbum {
		m.AlbumID, m.AlbumName = m.SourceID, m.SourceName
	} else if m.SourceKind == "" && m.AlbumID != "" {
		m.SourceKind, m.SourceID, m.SourceName = SourceKindAlbum, m.AlbumID, m.AlbumName
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding manifest: %w", err)
	}
	path := filepath.Join(targetDir, ManifestFileName)
	tmp, err := os.CreateTemp(targetDir, ManifestFileName+".tmp-*")
	if err != nil {
		return fmt.Errorf("creating temporary manifest file: %w", err)
	}
	tmpPath := tmp.Name()
	_, writeErr := tmp.Write(data)
	closeErr := tmp.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(tmpPath)
		if writeErr != nil {
			return fmt.Errorf("writing manifest %q: %w", path, writeErr)
		}
		return fmt.Errorf("writing manifest %q: %w", path, closeErr)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("writing manifest %q: %w", path, err)
	}
	// Best-effort migration: drop the legacy file once the new one lands.
	if path != filepath.Join(targetDir, legacyManifestFileName) {
		_ = os.Remove(filepath.Join(targetDir, legacyManifestFileName))
	}
	return nil
}

// ResolveAlbum finds exactly one album given albumID (preferred, GET
// /albums/{id}) or, if albumID is nil, albumName (GET /albums?name=...).
// The caller (command layer) is responsible for ensuring exactly one of the
// two is provided. A name lookup errors if it matches zero or more than one
// album — Immich does not enforce unique album names — listing the matches'
// IDs so the caller can switch to --album-id.
func ResolveAlbum(ctx context.Context, c *client.Client, albumID *openapi_types.UUID, albumName string) (immichapi.AlbumResponseDto, error) {
	if albumID != nil {
		resp, err := c.API.GetAlbumInfoWithResponse(ctx, *albumID, &immichapi.GetAlbumInfoParams{})
		if err == nil {
			err = client.Check(resp, http.StatusOK)
		}
		if err != nil {
			return immichapi.AlbumResponseDto{}, fmt.Errorf("fetching album %s: %w", albumID.String(), err)
		}
		if resp.JSON200 == nil {
			return immichapi.AlbumResponseDto{}, fmt.Errorf("fetching album %s: response had no body", albumID.String())
		}
		return *resp.JSON200, nil
	}

	resp, err := c.API.GetAllAlbumsWithResponse(ctx, &immichapi.GetAllAlbumsParams{Name: &albumName})
	if err == nil {
		err = client.Check(resp, http.StatusOK)
	}
	if err != nil {
		return immichapi.AlbumResponseDto{}, fmt.Errorf("searching albums named %q: %w", albumName, err)
	}
	if resp.JSON200 == nil || len(*resp.JSON200) == 0 {
		return immichapi.AlbumResponseDto{}, fmt.Errorf("no album named %q found", albumName)
	}
	matches := *resp.JSON200
	if len(matches) > 1 {
		ids := make([]string, len(matches))
		for i, a := range matches {
			ids[i] = a.Id.String()
		}
		return immichapi.AlbumResponseDto{}, fmt.Errorf("%d albums are named %q (%s) — use --album-id to disambiguate", len(matches), albumName, strings.Join(ids, ", "))
	}
	return matches[0], nil
}

// FetchFilteredAlbumAssets fetches every asset in albumID (paginated) and,
// if ignoreVideos, drops VIDEO assets.
func FetchFilteredAlbumAssets(ctx context.Context, c *client.Client, albumID openapi_types.UUID, ignoreVideos bool) ([]immichapi.AssetResponseDto, error) {
	assets, err := FetchAlbumAssets(ctx, c, albumID)
	if err != nil {
		return nil, err
	}
	if ignoreVideos {
		assets = FilterOutVideos(assets)
	}
	return assets, nil
}

// fetchAssetStream requests one asset (original, or a thumbnail-endpoint
// variant, per size) and returns its body stream (caller must close it)
// plus the file extension to use: the original file's own extension for
// DownloadSizeOriginal, or sniffed from the actual response Content-Type for
// every other variant (see ExtensionForContentType). Length is the response
// ContentLength, or -1 when unknown (chunked).
func fetchAssetStream(ctx context.Context, c *client.Client, a immichapi.AssetResponseDto, size DownloadSize) (io.ReadCloser, string, int64, error) {
	switch size {
	case DownloadSizeOriginal:
		resp, err := c.API.DownloadAsset(ctx, a.Id, nil)
		if err != nil {
			return nil, "", -1, fmt.Errorf("downloading original: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			defer func() { _ = resp.Body.Close() }()
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			return nil, "", -1, fmt.Errorf("server returned %s (expected 200): %s", resp.Status, strings.TrimSpace(string(body)))
		}
		length := resp.ContentLength
		if length <= 0 {
			length = -1
		}
		return resp.Body, filepath.Ext(a.OriginalFileName), length, nil

	case DownloadSizeFullsize, DownloadSizePreview, DownloadSizeThumbnail:
		// GET /assets/{id}/thumbnail?size=fullsize|preview|thumbnail. The
		// original is never requested here: it is not part of the
		// AssetMediaSize enum and is fetched from the dedicated original
		// endpoint instead (see the DownloadSizeOriginal case above).
		requestedSize := immichapi.AssetMediaSize(size)
		resp, err := c.API.ViewAsset(ctx, a.Id, &immichapi.ViewAssetParams{Size: &requestedSize})
		if err != nil {
			return nil, "", -1, fmt.Errorf("downloading %s: %w", size, err)
		}
		if resp.StatusCode != http.StatusOK {
			defer func() { _ = resp.Body.Close() }()
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			return nil, "", -1, fmt.Errorf("server returned %s (expected 200): %s", resp.Status, strings.TrimSpace(string(body)))
		}
		length := resp.ContentLength
		if length <= 0 {
			length = -1
		}
		return resp.Body, ExtensionForContentType(resp.Header.Get("Content-Type")), length, nil

	default:
		return nil, "", -1, fmt.Errorf("unsupported download-album size %q (must be %q, %q, %q, or %q)", size, DownloadSizeOriginal, DownloadSizeFullsize, DownloadSizePreview, DownloadSizeThumbnail)
	}
}

// shouldResize reports whether downloadAssetFile should run ImageMagick
// against this asset's downloaded stream. GET /assets/{id}/thumbnail
// (fullsize, preview, or thumbnail) always returns a static preview image
// regardless of the asset's own Type (Immich generates an image thumbnail
// even for videos), so resize is always safe when enabled for any of
// those three variants. GET /assets/{id}/original returns the asset's real
// file, though — running ImageMagick against a video (or audio/other)
// original would treat it as a sequence of frames and either fail or
// silently produce one JPEG per frame, so original-size resize is
// restricted to Type == IMAGE. Pure (no network) so this decision is
// directly unit-testable.
func shouldResize(resize ResizeOptions, size DownloadSize, assetType immichapi.AssetTypeEnum) bool {
	if !resize.Enabled {
		return false
	}
	if size != DownloadSizeOriginal {
		return true
	}
	return assetType == immichapi.IMAGE
}

// shouldResizeVideo reports whether downloadAssetFile should run ffmpeg
// against this asset's downloaded stream. GET /assets/{id}/thumbnail
// (fullsize, preview, or thumbnail) is always a static preview image,
// never a video stream, even for a VIDEO asset — so this only ever
// applies to --size original, and only for Type == VIDEO. Pure (no
// network) so this decision is directly unit-testable.
func shouldResizeVideo(resizeVideo ResizeVideoOptions, size DownloadSize, assetType immichapi.AssetTypeEnum) bool {
	if !resizeVideo.Enabled {
		return false
	}
	if size != DownloadSizeOriginal {
		return false
	}
	return assetType == immichapi.VIDEO
}

// effectiveSize resolves the actual DownloadSize to request for one
// asset, given the run's configured --size and --resize-video-preset
// option. VIDEO assets are always fetched as DownloadSizeOriginal when
// ResizeVideo is enabled, regardless of the configured size: many videos
// have no usable fullsize/preview/thumbnail rendition at all (or only ever
// a static placeholder frame), and ffmpeg needs the real video stream to
// transcode anyway. This lets one run mix a smaller --size (e.g. preview,
// the default) for photos/other assets with full-quality video download
// and transcoding in the same command — see printDownloadSizePlan in the
// commands package for the user-facing summary of this behavior. Pure (no
// network) so this decision is directly unit-testable.
func effectiveSize(size DownloadSize, resizeVideo ResizeVideoOptions, assetType immichapi.AssetTypeEnum) DownloadSize {
	if resizeVideo.Enabled && assetType == immichapi.VIDEO {
		return DownloadSizeOriginal
	}
	return size
}

// downloadAssetFile downloads one asset (original, or a fullsize/preview/
// thumbnail variant, per the effective size — see effectiveSize) to
// destBasePath + <extension>, and returns the full destination path used.
// Exactly one of shouldResize / shouldResizeVideo can ever be true
// for a given asset (an asset's Type is never both IMAGE and VIDEO): if
// shouldResize, the downloaded file is first saved to a temporary path,
// then re-encoded to destBasePath+".jpg" via RunImageMagickResize; if
// shouldResizeVideo, likewise re-encoded to destBasePath+".mp4" via
// RunFFmpegResize. Either way the temporary file is removed afterwards.
// Otherwise (both disabled, or this asset/size doesn't qualify — e.g. a
// video downloaded as --size original with only --resize set) the file is
// saved as-is in its natural format.
func downloadAssetFile(ctx context.Context, c *client.Client, a immichapi.AssetResponseDto, size DownloadSize, destBasePath string, resize ResizeOptions, resizeVideo ResizeVideoOptions, prog *ByteProgress) (string, error) {
	size = effectiveSize(size, resizeVideo, a.Type)

	body, ext, length, err := fetchAssetStream(ctx, c, a, size)
	if err != nil {
		return "", err
	}
	defer func() { _ = body.Close() }()

	var src io.Reader = body
	if prog != nil {
		prog.Label = a.OriginalFileName
		prog.Total = length
		src = prog.Wrap(body)
		defer prog.Finish()
	}

	resizeImage := shouldResize(resize, size, a.Type)
	transcodeVideo := shouldResizeVideo(resizeVideo, size, a.Type)

	rawPath := destBasePath + ext
	if resizeImage || transcodeVideo {
		// Download to a distinct temporary path so a same-extension source
		// (e.g. an original that's already .jpg) never collides with the
		// final output path.
		rawPath = destBasePath + ".download-tmp" + ext
	}
	if err := writeAssetFile(rawPath, src); err != nil {
		return "", err
	}

	switch {
	case resizeImage:
		finalPath := destBasePath + ".jpg"
		resizeErr := RunImageMagickResize(ctx, rawPath, finalPath, resize)
		_ = os.Remove(rawPath) // always clean up the temporary raw download
		if resizeErr != nil {
			return "", fmt.Errorf("resizing with ImageMagick: %w", resizeErr)
		}
		return finalPath, nil

	case transcodeVideo:
		finalPath := destBasePath + ".mp4"
		resizeErr := RunFFmpegResize(ctx, rawPath, finalPath, resizeVideo)
		_ = os.Remove(rawPath) // always clean up the temporary raw download
		if resizeErr != nil {
			return "", fmt.Errorf("resizing with ffmpeg: %w", resizeErr)
		}
		return finalPath, nil

	default:
		return rawPath, nil
	}
}

func writeAssetFile(path string, r io.Reader) error {
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("creating file %q: %w", path, err)
	}
	if _, err := io.Copy(f, r); err != nil {
		_ = f.Close()
		return fmt.Errorf("writing file %q: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("closing file %q: %w", path, err)
	}
	return nil
}

// downloadTempFileGlob matches the temporary raw-download files
// downloadAssetFile creates while --resize / --resize-video-preset
// converts a file (see downloadAssetFile). They are always removed right
// after conversion, whether it succeeds or fails, within the same run —
// but a run interrupted mid-conversion (Ctrl+C, crash, killed process)
// never reaches that cleanup, leaving one behind. Any match found at the
// start of a later run is therefore always debris from an earlier
// interrupted run and safe to delete.
const downloadTempFileGlob = "*.download-tmp.*"

// cleanStaleDownloadTempFiles removes any leftover files matching
// downloadTempFileGlob in targetDir. It is best-effort: a failure to
// remove one file is reported to stderr but does not stop the run.
func cleanStaleDownloadTempFiles(targetDir string) {
	matches, err := filepath.Glob(filepath.Join(targetDir, downloadTempFileGlob))
	if err != nil || len(matches) == 0 {
		return
	}
	for _, m := range matches {
		if err := os.Remove(m); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not remove stale temp file %q (left over from an interrupted previous run): %v\n", m, err)
			continue
		}
		fmt.Printf("Removed stale temp file from an interrupted previous run: %s\n", m)
	}
}

// DownloadAlbum is the plain (non-sync) mode: it fetches, filters, and
// downloads every matching asset into targetDir, one HTTP request per
// asset, always overwriting any existing file of the same name. It builds
// no manifest and never deletes anything — reusable as a one-shot "get me
// this album's files" command. In dry-run mode it only prints the planned
// downloads.
func DownloadAlbum(ctx context.Context, c *client.Client, album immichapi.AlbumResponseDto, targetDir string, opts DownloadAlbumOptions) error {
	assets, err := FetchFilteredAlbumAssets(ctx, c, album.Id, opts.IgnoreVideos)
	if err != nil {
		return fmt.Errorf("fetching album assets: %w", err)
	}

	if opts.DryRun {
		fmt.Printf("[dry-run] download-album %q: would download %d asset(s) (size=%s) into %s\n", album.AlbumName, len(assets), opts.Size, targetDir)
		for _, a := range assets {
			fmt.Printf("[dry-run]   %s (%s)\n", a.OriginalFileName, a.Id)
		}
		return nil
	}

	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return fmt.Errorf("creating target directory %q: %w", targetDir, err)
	}
	cleanStaleDownloadTempFiles(targetDir)

	names := AssignLocalNames(assets, opts.TimestampPrefix)
	progress := NewProgress(len(assets))
	order := make(map[string]int, len(assets))
	for i, a := range assets {
		order[a.Id.String()] = i
	}
	return RunBatch(assets,
		func(a immichapi.AssetResponseDto) string { return a.OriginalFileName },
		func(a immichapi.AssetResponseDto) error {
			progress.Step(a.OriginalFileName)
			base := filepath.Join(targetDir, names[a.Id.String()])
			prog := NewByteProgress(a.OriginalFileName, -1, order[a.Id.String()]+1, len(assets), opts.Quiet)
			dest, err := downloadAssetFile(ctx, c, a, opts.Size, base, opts.Resize, opts.ResizeVideo, prog)
			if err != nil {
				return err
			}
			fmt.Printf("Saved %s\n", dest)
			return nil
		},
	)
}

// SyncPlan is the result of classifying every filtered remote asset against
// a target directory's existing Manifest (see ComputeSyncPlan).
type SyncPlan struct {
	// Additions are assets not yet tracked in the manifest.
	Additions []immichapi.AssetResponseDto
	// Updates are tracked assets whose checksum has changed since the last
	// sync.
	Updates []immichapi.AssetResponseDto
	// Unchanged are tracked assets whose checksum is identical; nothing to
	// do for them.
	Unchanged []immichapi.AssetResponseDto
	// Removals are manifest entries whose asset ID is no longer present
	// among the (filtered) remote assets — the local file would be deleted.
	Removals []ManifestRemoval
}

// ManifestRemoval is one manifest entry ComputeSyncPlan found to no longer
// correspond to any (filtered) album asset.
type ManifestRemoval struct {
	AssetID  string
	FileName string
}

// ComputeSyncPlan classifies assets (already filtered, e.g. by
// FetchFilteredAlbumAssets) against manifest. Pure (no network, no
// filesystem access) so the decision logic is unit-testable directly.
func ComputeSyncPlan(assets []immichapi.AssetResponseDto, manifest Manifest) SyncPlan {
	var plan SyncPlan
	present := make(map[string]bool, len(assets))
	for _, a := range assets {
		id := a.Id.String()
		present[id] = true
		if prev, ok := manifest.Assets[id]; !ok {
			plan.Additions = append(plan.Additions, a)
		} else if prev.Checksum != a.Checksum {
			plan.Updates = append(plan.Updates, a)
		} else {
			plan.Unchanged = append(plan.Unchanged, a)
		}
	}

	var removedIDs []string
	for id := range manifest.Assets {
		if !present[id] {
			removedIDs = append(removedIDs, id)
		}
	}
	sort.Strings(removedIDs)
	for _, id := range removedIDs {
		plan.Removals = append(plan.Removals, ManifestRemoval{AssetID: id, FileName: manifest.Assets[id].FileName})
	}
	return plan
}

// PlanAlbumSync is the read-only "getting the information" phase of --sync:
// it loads the target directory's existing manifest (if any), fetches and
// filters the album's current assets, and classifies them with
// ComputeSyncPlan. It performs no writes and is used both for --dry-run and
// as the first phase of a real sync run (see ApplyAlbumSync).
//
// It refuses to proceed if an existing manifest names a different album, or
// was built with a different --size, than the current run — either would
// make removal detection unsafe or nonsensical; the caller should point
// --target-dir at a fresh folder instead.
func PlanAlbumSync(ctx context.Context, c *client.Client, album immichapi.AlbumResponseDto, targetDir string, opts DownloadAlbumOptions) ([]immichapi.AssetResponseDto, SyncPlan, Manifest, error) {
	return PlanSync(ctx, c, SyncSource{Kind: SourceKindAlbum, ID: album.Id.String(), Name: album.AlbumName}, targetDir, opts, func(ctx context.Context) ([]immichapi.AssetResponseDto, error) {
		return FetchFilteredAlbumAssets(ctx, c, album.Id, opts.IgnoreVideos)
	})
}

// checkManifestOptions guards against mixing conventions in one folder.
func checkManifestOptions(targetDir string, manifest Manifest, opts DownloadAlbumOptions) error {
	if manifest.Size != "" && manifest.Size != opts.Size {
		return fmt.Errorf("manifest in %q was created with --size %s, not %s — use a different --target-dir to switch", targetDir, manifest.Size, opts.Size)
	}
	if manifest.Resize != opts.Resize.Enabled {
		return fmt.Errorf("manifest in %q was created with --resize=%t, not %t — use a different --target-dir to switch", targetDir, manifest.Resize, opts.Resize.Enabled)
	}
	if manifest.ResizeVideoPreset != resizeVideoPresetOf(opts.ResizeVideo) {
		return fmt.Errorf("manifest in %q was created with --resize-video-preset=%q, not %q — use a different --target-dir to switch", targetDir, manifest.ResizeVideoPreset, resizeVideoPresetOf(opts.ResizeVideo))
	}
	if manifest.TimestampPrefix != opts.TimestampPrefix {
		return fmt.Errorf("manifest in %q was created with --timestamp-prefix=%t, not %t — use a different --target-dir to switch", targetDir, manifest.TimestampPrefix, opts.TimestampPrefix)
	}
	return nil
}

// ApplyAlbumSync executes plan against targetDir: downloads every asset in
// plan.Additions and plan.Updates, deletes the local file for every
// plan.Removals entry, and persists the updated manifest along the way —
// stamping it with album/opts.Size/etc. so future runs can validate against
// it. The manifest is saved to disk after every single removal and every
// successful download (not just once at the end): interrupting a long sync
// (Ctrl+C, crash, closed terminal) never loses more than the one item that
// was in flight, and every previously downloaded/removed file is correctly
// reflected on the next run. Downloads continue on a per-asset error and
// are summarized at the end (the usual bulk convention), but a local-file
// deletion error aborts immediately — leaving the manifest as of the last
// successful save is safer than continuing once disk state and the
// manifest may have diverged.
func ApplyAlbumSync(ctx context.Context, c *client.Client, album immichapi.AlbumResponseDto, targetDir string, allAssets []immichapi.AssetResponseDto, plan SyncPlan, manifest Manifest, opts DownloadAlbumOptions) error {
	return ApplySync(ctx, c, SyncSource{Kind: SourceKindAlbum, ID: album.Id.String(), Name: album.AlbumName}, targetDir, allAssets, plan, manifest, opts)
}

// ApplySync executes plan against targetDir: downloads every asset in
// plan.Additions and plan.Updates, deletes the local file for every
// plan.Removals entry, and persists the updated manifest along the way —
// stamping it with source/opts.Size/etc. so future runs can validate against
// it. The manifest is saved to disk after every single removal and every
// successful download (not just once at the end): interrupting a long sync
// (Ctrl+C, crash, closed terminal) never loses more than the one item that
// was in flight, and every previously downloaded/removed file is correctly
// reflected on the next run. Downloads continue on a per-asset error and
// are summarized at the end (the usual bulk convention), but a local-file
// deletion error aborts immediately — leaving the manifest as of the last
// successful save is safer than continuing once disk state and the
// manifest may have diverged.
func ApplySync(ctx context.Context, c *client.Client, source SyncSource, targetDir string, allAssets []immichapi.AssetResponseDto, plan SyncPlan, manifest Manifest, opts DownloadAlbumOptions) error {
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return fmt.Errorf("creating target directory %q: %w", targetDir, err)
	}
	cleanStaleDownloadTempFiles(targetDir)
	if manifest.Assets == nil {
		manifest.Assets = map[string]ManifestAsset{}
	}
	manifest.stampSource(source.Kind, source.ID, source.Name)
	manifest.Size = opts.Size
	manifest.Resize = opts.Resize.Enabled
	manifest.ResizeVideoPreset = resizeVideoPresetOf(opts.ResizeVideo)
	manifest.TimestampPrefix = opts.TimestampPrefix

	// Persist the (possibly brand-new) manifest metadata immediately, before
	// any removal/download runs, so even an interruption during the very
	// first item leaves a valid manifest behind rather than none at all.
	if err := SaveManifest(targetDir, manifest); err != nil {
		return err
	}

	removeProgress := NewProgress(len(plan.Removals))
	for _, r := range plan.Removals {
		removeProgress.Step(r.FileName)
		path := filepath.Join(targetDir, r.FileName)
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("deleting %q: %w", path, err)
		}
		delete(manifest.Assets, r.AssetID)
		if err := SaveManifest(targetDir, manifest); err != nil {
			return err
		}
		fmt.Printf("Removed %s (asset no longer in %s)\n", path, source.Kind)
	}

	names := AssignLocalNames(allAssets, opts.TimestampPrefix)
	toDownload := make([]immichapi.AssetResponseDto, 0, len(plan.Additions)+len(plan.Updates))
	toDownload = append(toDownload, plan.Additions...)
	toDownload = append(toDownload, plan.Updates...)

	downloadProgress := NewProgress(len(toDownload))
	dlOrder := make(map[string]int, len(toDownload))
	for i, a := range toDownload {
		dlOrder[a.Id.String()] = i
	}
	return RunBatch(toDownload,
		func(a immichapi.AssetResponseDto) string { return a.OriginalFileName },
		func(a immichapi.AssetResponseDto) error {
			downloadProgress.Step(a.OriginalFileName)
			base := filepath.Join(targetDir, names[a.Id.String()])
			prog := NewByteProgress(a.OriginalFileName, -1, dlOrder[a.Id.String()]+1, len(toDownload), opts.Quiet)
			dest, err := downloadAssetFile(ctx, c, a, opts.Size, base, opts.Resize, opts.ResizeVideo, prog)
			if err != nil {
				return err
			}
			manifest.Assets[a.Id.String()] = ManifestAsset{
				FileName: filepath.Base(dest),
				Checksum: a.Checksum,
				Type:     string(a.Type),
			}
			if err := SaveManifest(targetDir, manifest); err != nil {
				return fmt.Errorf("saving manifest after downloading %q: %w", a.OriginalFileName, err)
			}
			fmt.Printf("Saved %s\n", dest)
			return nil
		},
	)
}
