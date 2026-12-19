package workflows

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/dhcgn/immich-admin-cli/internal/client"
	"github.com/dhcgn/immich-admin-cli/internal/immichapi"
)

// ReplacePair identifies one existing asset to replace and the local file to
// replace it with.
type ReplacePair struct {
	AssetID     openapi_types.UUID
	NewFilePath string
	// Upload is passed to UploadAssetFile for the replacement upload (e.g. to
	// carry over the original's fileCreatedAt). Zero value = file mtime.
	Upload UploadOptions
}

// ReplaceAssetOptions controls the replace-asset workflow.
type ReplaceAssetOptions struct {
	// DryRun prints the planned steps without calling the API.
	DryRun bool
	// Force permanently deletes the original instead of trashing it. Only
	// relevant when KeepOriginal is false.
	Force bool
	// KeepOriginal, when true, skips the "remove original" step entirely
	// (it is not added to the step list at all), leaving the old asset
	// completely untouched.
	KeepOriginal bool
	// RollbackOnFailure, when true, best-effort trashes the newly uploaded
	// asset if any step after the upload fails, so a verified-bad duplicate is
	// not left behind. The original is left untouched (removal is always last
	// and only runs after every earlier step succeeded).
	RollbackOnFailure bool
	// Tag is the calling workflow's marker tag, put on the new asset in
	// addition to the original's own tags. Empty means ReplaceAssetTag.
	Tag string
	// Out receives step logging; nil means os.Stdout.
	Out io.Writer
}

// ReplaceAsset uploads pair.NewFilePath as a new asset, verifies the upload,
// copies metadata from pair.AssetID onto the new asset, and — unless
// opts.KeepOriginal is set — removes the original asset. It implements the
// `client-workflow replace-asset` steps documented in README.md:
//
//  1. Upload the new file as a new asset
//  2. Verify the upload (asset exists, checksum matches the local file)
//  3. Copy metadata from the old asset (albums, favorite, shared links,
//     sidecar, stack association)
//  4. Copy tags from the old asset (PUT /assets/copy does not cover tags) and
//     add the marker tag opts.Tag
//  5. Remove the old asset (to trash by default; Force for permanent
//     deletion) — only when !opts.KeepOriginal
//
// It returns the new asset's ID (zero in dry-run). The destructive step (5)
// is only ever appended to the step list when it is meant to run, and it is
// always last, so a failure in any earlier step leaves the original asset
// untouched.
func ReplaceAsset(ctx context.Context, c *client.Client, pair ReplacePair, opts ReplaceAssetOptions) (openapi_types.UUID, error) {
	label := pair.AssetID.String()
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	tag := opts.Tag
	if tag == "" {
		tag = ReplaceAssetTag
	}

	var newAssetID openapi_types.UUID

	steps := []Step{
		{
			Name: fmt.Sprintf("Upload new file %s", pair.NewFilePath),
			Run: func(ctx context.Context) error {
				id, err := UploadAssetFile(ctx, c, pair.NewFilePath, pair.Upload)
				if err != nil {
					return err
				}
				newAssetID = id
				return nil
			},
		},
		{
			Name: "Verify upload (checksum matches local file)",
			Run: func(ctx context.Context) error {
				return verifyUploadedAsset(ctx, c, newAssetID, pair.NewFilePath)
			},
		},
		{
			Name: "Copy metadata from original asset",
			Run: func(ctx context.Context) error {
				return copyAssetMetadata(ctx, c, pair.AssetID, newAssetID)
			},
		},
		{
			Name: fmt.Sprintf("Copy tags from original asset and tag with %q", tag),
			Run: func(ctx context.Context) error {
				return copyAssetTags(ctx, c, pair.AssetID, newAssetID, tag)
			},
		},
	}

	if !opts.KeepOriginal {
		steps = append(steps, Step{
			Name: "Remove original asset",
			Run: func(ctx context.Context) error {
				return removeOriginalAsset(ctx, c, pair.AssetID, opts.Force)
			},
		})
	}

	if err := RunSteps(ctx, RunOptions{DryRun: opts.DryRun, Out: out}, label, steps); err != nil {
		// A post-upload step failed: the original is still untouched (removal
		// is always the last step). Best-effort trash the new upload so a
		// verified-bad duplicate is not left behind.
		if opts.RollbackOnFailure && !opts.DryRun && newAssetID != (openapi_types.UUID{}) {
			if rbErr := removeOriginalAsset(ctx, c, newAssetID, false); rbErr != nil {
				_, _ = fmt.Fprintf(out, "%s: warning: rollback of new asset %s failed: %v\n", label, newAssetID, rbErr)
			} else {
				_, _ = fmt.Fprintf(out, "%s: rolled back new asset %s (moved to trash)\n", label, newAssetID)
			}
		}
		return openapi_types.UUID{}, err
	}

	if !opts.DryRun {
		_, _ = fmt.Fprintf(out, "Replaced %s with new asset %s (%s)\n", pair.AssetID, newAssetID, filepath.Base(pair.NewFilePath))
	}
	return newAssetID, nil
}

// verifyUploadedAsset confirms the newly uploaded asset exists and its
// server-side checksum matches the local file's SHA1.
func verifyUploadedAsset(ctx context.Context, c *client.Client, newAssetID openapi_types.UUID, path string) error {
	resp, err := c.API.GetAssetInfoWithResponse(ctx, newAssetID, nil)
	if err == nil {
		err = client.Check(resp, http.StatusOK)
	}
	if err != nil {
		return fmt.Errorf("fetching uploaded asset info: %w", err)
	}

	localChecksum, err := fileSHA1Base64(path)
	if err != nil {
		return fmt.Errorf("computing local checksum: %w", err)
	}
	if resp.JSON200.Checksum != localChecksum {
		return fmt.Errorf("checksum mismatch: server has %q, local file has %q", resp.JSON200.Checksum, localChecksum)
	}
	return nil
}

// copyAssetMetadata copies album, favorite, shared-link, sidecar, and stack
// association from sourceID to targetID via PUT /assets/copy.
func copyAssetMetadata(ctx context.Context, c *client.Client, sourceID, targetID openapi_types.UUID) error {
	resp, err := c.API.CopyAssetWithResponse(ctx, immichapi.AssetCopyDto{
		SourceId: sourceID,
		TargetId: targetID,
	})
	if err == nil {
		err = client.Check(resp, http.StatusNoContent)
	}
	if err != nil {
		return fmt.Errorf("copying asset metadata: %w", err)
	}
	return nil
}

// replacementFilePath returns tempDir/<assetID>/<base of originalFileName>.
// The upload's multipart file name becomes the new asset's originalFileName,
// so a replacement must keep the original's exact name (a "<id>_repaired.jpg"
// temp name would rename the photo in Immich).
func replacementFilePath(tempDir string, assetID openapi_types.UUID, originalFileName string) (string, error) {
	dir := filepath.Join(tempDir, assetID.String())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("creating temp dir: %w", err)
	}
	return filepath.Join(dir, filepath.Base(originalFileName)), nil
}

// copyAssetTags re-applies sourceID's tags to targetID (GET /assets/{id} +
// PUT /tags/assets; PUT /assets/copy does not copy tags) and adds markerTag,
// creating it if needed.
func copyAssetTags(ctx context.Context, c *client.Client, sourceID, targetID openapi_types.UUID, markerTag string) error {
	info, err := c.API.GetAssetInfoWithResponse(ctx, sourceID, nil)
	if err == nil {
		err = client.Check(info, http.StatusOK)
	}
	if err != nil {
		return fmt.Errorf("fetching original asset tags: %w", err)
	}
	markerID, err := ResolveOrCreateTag(ctx, c, markerTag)
	if err != nil {
		return err
	}
	tagIDs := []openapi_types.UUID{markerID}
	if info.JSON200.Tags != nil {
		for _, t := range *info.JSON200.Tags {
			if t.Id != markerID {
				tagIDs = append(tagIDs, t.Id)
			}
		}
	}
	resp, err := c.API.BulkTagAssetsWithResponse(ctx, immichapi.TagBulkAssetsDto{
		AssetIds: []openapi_types.UUID{targetID},
		TagIds:   tagIDs,
	})
	if err == nil {
		err = client.Check(resp, http.StatusOK)
	}
	if err != nil {
		return fmt.Errorf("tagging new asset: %w", err)
	}
	return nil
}

// removeOriginalAsset deletes the original asset (DELETE /assets), trashing
// it by default or permanently deleting it when force is true.
func removeOriginalAsset(ctx context.Context, c *client.Client, id openapi_types.UUID, force bool) error {
	resp, err := c.API.DeleteAssetsWithResponse(ctx, immichapi.AssetBulkDeleteDto{
		Ids:   []openapi_types.UUID{id},
		Force: &force,
	})
	if err == nil {
		err = client.Check(resp, http.StatusNoContent)
	}
	if err != nil {
		return fmt.Errorf("removing original asset: %w", err)
	}
	return nil
}

// fileSHA1Base64 returns the base64-standard-encoded SHA1 hash of the file
// at path, matching the format Immich reports in AssetResponseDto.Checksum.
func fileSHA1Base64(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	h := sha1.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(h.Sum(nil)), nil
}
