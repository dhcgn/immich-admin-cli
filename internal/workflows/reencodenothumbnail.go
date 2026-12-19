package workflows

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"os"
	"path/filepath"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/dhcgn/immich-admin-cli/internal/client"
	"github.com/dhcgn/immich-admin-cli/internal/immichapi"
)

// Outcomes of the reencode-no-thumbnail workflow (ReencodeResult.Outcome).
const (
	ReencodeOutcomeReencoded   = "reencoded"   // replaced by a re-encoded copy
	ReencodeOutcomeReencodable = "reencodable" // dry-run: would be replaced
	ReencodeOutcomeSkipped     = "skipped"     // not applicable / Go cannot decode it
	ReencodeOutcomeError       = "error"       // a step failed; original untouched
)

// ErrJPEGDecode marks a file Go's image/jpeg cannot decode either: such an
// asset is reported as skipped, not as an error.
var ErrJPEGDecode = errors.New("go image/jpeg cannot decode")

// ReencodeOptions controls ReencodeNoThumbnail.
type ReencodeOptions struct {
	// Quality is the JPEG quality (1-100) of the re-encoded file.
	Quality      int
	DryRun       bool
	Force        bool
	KeepOriginal bool
	// TempDir is the per-run scratch directory; it must exist.
	TempDir string
	// Out receives progress logging; nil means os.Stdout.
	Out io.Writer
}

// ReencodeResult is the per-asset result (also the --json output row).
type ReencodeResult struct {
	AssetID          string `json:"assetId"`
	OriginalFileName string `json:"originalFileName,omitempty"`
	Outcome          string `json:"outcome"`
	NewAssetID       string `json:"newAssetId,omitempty"`
	Reason           string `json:"reason,omitempty"`
}

// ReencodeNoThumbnail repairs a JPEG asset that Immich's strict decoder
// (libvips + jpegli) rejects, so it never gets a thumbhash: it downloads the
// original, decodes it with Go's more tolerant image/jpeg, re-encodes it (EXIF,
// XMP, ICC and comments carried over), decodes the result once more as a
// self-check, and re-imports it via ReplaceAsset under the original's exact
// file name. Assets that already have a thumbhash, are not JPEGs, or that Go
// cannot decode either are skipped untouched.
func ReencodeNoThumbnail(ctx context.Context, c *client.Client, assetID openapi_types.UUID, opts ReencodeOptions) ReencodeResult {
	res := ReencodeResult{AssetID: assetID.String()}
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	fail := func(err error) ReencodeResult {
		res.Outcome, res.Reason = ReencodeOutcomeError, err.Error()
		return res
	}
	skip := func(reason string) ReencodeResult {
		res.Outcome, res.Reason = ReencodeOutcomeSkipped, reason
		_, _ = fmt.Fprintf(out, "%s: skipped (%s)\n", assetID, reason)
		return res
	}

	infoResp, err := c.API.GetAssetInfoWithResponse(ctx, assetID, nil)
	if err == nil {
		err = client.Check(infoResp, http.StatusOK)
	}
	if err != nil {
		return fail(fmt.Errorf("fetching asset info: %w", err))
	}
	info := infoResp.JSON200
	res.OriginalFileName = info.OriginalFileName

	// Re-uploading an asset that already decodes fine buys nothing, and the
	// unchanged-pixels case risks a duplicate-checksum abort.
	if info.Thumbhash != nil && *info.Thumbhash != "" {
		return skip("already has a thumbhash")
	}
	if info.Type != immichapi.IMAGE || !isJPEGName(info.OriginalFileName) {
		return skip(fmt.Sprintf("%s %q is not a JPEG image", info.Type, info.OriginalFileName))
	}

	srcPath := filepath.Join(opts.TempDir, assetID.String()+"_orig"+filepath.Ext(info.OriginalFileName))
	if err := downloadOriginalTo(ctx, c, assetID, srcPath); err != nil {
		return fail(fmt.Errorf("downloading original: %w", err))
	}
	defer func() { _ = os.Remove(srcPath) }()

	data, err := os.ReadFile(srcPath)
	if err != nil {
		return fail(err)
	}
	reencoded, err := ReencodeJPEG(data, opts.Quality)
	if errors.Is(err, ErrJPEGDecode) {
		return skip(err.Error())
	}
	if err != nil {
		return fail(err)
	}

	newPath, err := replacementFilePath(opts.TempDir, assetID, info.OriginalFileName)
	if err != nil {
		return fail(err)
	}
	if err := os.WriteFile(newPath, reencoded, 0o600); err != nil {
		return fail(fmt.Errorf("writing re-encoded file: %w", err))
	}
	defer func() { _ = os.Remove(newPath) }()

	_, _ = fmt.Fprintf(out, "%s: Go decode ok, re-encoded at quality %d (%d → %d bytes), re-importing\n",
		assetID, opts.Quality, len(data), len(reencoded))

	visibility := info.Visibility
	newID, err := ReplaceAsset(ctx, c, ReplacePair{
		AssetID:     assetID,
		NewFilePath: newPath,
		// Keep the original's dates for files whose EXIF carries none.
		Upload: UploadOptions{
			FileCreatedAt:  &info.FileCreatedAt,
			FileModifiedAt: &info.FileModifiedAt,
			Visibility:     &visibility,
		},
	}, ReplaceAssetOptions{
		DryRun:            opts.DryRun,
		Force:             opts.Force,
		KeepOriginal:      opts.KeepOriginal,
		RollbackOnFailure: true,
		Tag:               ReencodeNoThumbnailTag,
		Out:               out,
	})
	if err != nil {
		return fail(err)
	}
	if opts.DryRun {
		res.Outcome = ReencodeOutcomeReencodable
		return res
	}
	res.Outcome, res.NewAssetID = ReencodeOutcomeReencoded, newID.String()
	return res
}

// ReencodeJPEG decodes data with Go's image/jpeg, re-encodes it at quality,
// re-inserts the original's metadata segments (APP1 EXIF/XMP, APP2 ICC, COM)
// and decodes the result once more as a self-check. A decode failure of the
// input wraps ErrJPEGDecode.
func ReencodeJPEG(data []byte, quality int) ([]byte, error) {
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrJPEGDecode, err)
	}
	// A CMYK ICC profile would be wrong on the RGB/YCbCr output.
	_, isCMYK := img.(*image.CMYK)
	meta, err := jpegMetadataSegments(data, isCMYK)
	if err != nil {
		return nil, fmt.Errorf("reading metadata segments: %w", err)
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, fmt.Errorf("encoding JPEG: %w", err)
	}
	enc := buf.Bytes()
	// Go's encoder writes SOI then DQT, no APPn: splice metadata after SOI.
	result := make([]byte, 0, len(enc)+len(meta))
	result = append(result, enc[:2]...)
	result = append(result, meta...)
	result = append(result, enc[2:]...)

	if _, err := jpeg.Decode(bytes.NewReader(result)); err != nil {
		return nil, fmt.Errorf("self-check decode of re-encoded file failed: %w", err)
	}
	return result, nil
}

// jpegMetadataSegments returns the raw APP1 (EXIF/XMP), APP2 ICC_PROFILE
// (unless dropICC) and COM segments found before the first SOS. APP0 JFIF,
// APP14 Adobe (colour transform) and APP2 MPF (offsets into the old file)
// describe the old encoding and are dropped.
func jpegMetadataSegments(data []byte, dropICC bool) ([]byte, error) {
	if len(data) < 2 || data[0] != 0xFF || data[1] != 0xD8 {
		return nil, errors.New("missing SOI marker")
	}
	var meta []byte
	for i := 2; i+4 <= len(data); {
		if data[i] != 0xFF {
			return nil, fmt.Errorf("expected marker at offset %d", i)
		}
		m := data[i+1]
		switch {
		case m == 0xFF: // fill byte
			i++
			continue
		case m == 0xDA || m == 0xD9: // SOS / EOI: header done
			return meta, nil
		case m == 0x01 || (m >= 0xD0 && m <= 0xD7): // standalone markers
			i += 2
			continue
		}
		n := int(data[i+2])<<8 | int(data[i+3])
		if n < 2 || i+2+n > len(data) {
			return nil, fmt.Errorf("truncated segment 0x%02X at offset %d", m, i)
		}
		seg := data[i : i+2+n]
		if m == 0xE1 || m == 0xFE ||
			(m == 0xE2 && !dropICC && bytes.HasPrefix(seg[4:], []byte("ICC_PROFILE\x00"))) {
			meta = append(meta, seg...)
		}
		i += 2 + n
	}
	return meta, nil
}
