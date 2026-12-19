package commands

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	openapi_types "github.com/oapi-codegen/runtime/types"
	"github.com/urfave/cli/v3"

	"github.com/dhcgn/immich-admin-cli/internal/client"
	"github.com/dhcgn/immich-admin-cli/internal/immichapi"
	"github.com/dhcgn/immich-admin-cli/internal/workflows"
)

// assetsDownloadCommand returns the `download-original` subcommand
// (GET /assets/{id}/original, operationId downloadAsset).
func assetsDownloadCommand() *cli.Command {
	return &cli.Command{
		Name:      "download-original",
		Usage:     "Download original asset files (GET /assets/{id}/original)",
		ArgsUsage: "[ASSET_ID ...]",
		Flags: []cli.Flag{
			idsFileFlag(),
			&cli.StringFlag{
				Name:  "out-dir",
				Usage: "directory to save downloaded files into (default: current working directory)",
			},
			&cli.BoolFlag{Name: "quiet", Usage: "disable per-file progress bars on stderr"},
		},
		Action: assetsDownloadOriginal,
	}
}

func assetsDownloadOriginal(ctx context.Context, cmd *cli.Command) error {
	ids, err := collectIDs(cmd)
	if err != nil {
		return err
	}
	c, err := newClient(ctx, cmd)
	if err != nil {
		return err
	}

	outDir := cmd.String("out-dir")
	if outDir == "" {
		outDir = "."
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fmt.Errorf("creating output directory %q: %w", outDir, err)
	}

	// Fan out over the single-asset download endpoint: continue on per-ID
	// errors and report failures at the end (same convention as assetsInfo).
	failures := 0
	quiet := cmd.Bool("quiet")
	for i, id := range ids {
		prog := workflows.NewByteProgress(id.String(), -1, i+1, len(ids), quiet)
		if err := downloadOneAsset(ctx, c, id, outDir, prog); err != nil {
			fmt.Fprintf(os.Stderr, "Error: asset %s: %v\n", id, err)
			failures++
			continue
		}
	}

	if failures > 0 {
		return fmt.Errorf("%d of %d assets failed", failures, len(ids))
	}
	return nil
}

func downloadOneAsset(ctx context.Context, c *client.Client, id openapi_types.UUID, outDir string, prog *workflows.ByteProgress) error {
	infoResp, err := c.API.GetAssetInfoWithResponse(ctx, id, nil)
	if err == nil {
		err = client.Check(infoResp, http.StatusOK)
	}
	if err != nil {
		return fmt.Errorf("fetching asset info: %w", err)
	}
	originalFileName := infoResp.JSON200.OriginalFileName

	// DownloadAsset returns application/octet-stream, so the raw generated
	// method is used (never the buffering ...WithResponse variant) to avoid
	// loading multi-GB assets fully into memory.
	resp, err := c.API.DownloadAsset(ctx, id, nil)
	if err != nil {
		return fmt.Errorf("downloading asset: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("server returned %s (expected 200): %s", resp.Status, strings.TrimSpace(string(body)))
	}

	idStr := id.String()
	destPath := filepath.Join(outDir, idStr+"_"+originalFileName)

	if prog != nil {
		prog.Label = originalFileName
		prog.Total = resp.ContentLength
		if prog.Total <= 0 {
			prog.Total = -1
		}
	}

	f, err := os.Create(destPath)
	if err != nil {
		return fmt.Errorf("creating output file %q: %w", destPath, err)
	}

	var src io.Reader = resp.Body
	if prog != nil {
		src = prog.Wrap(resp.Body)
	}
	written, err := io.Copy(f, src)
	if prog != nil {
		prog.Finish()
	}
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("writing output file %q: %w", destPath, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("closing output file %q: %w", destPath, err)
	}

	fmt.Printf("Saved %s (%s)\n", destPath, formatBytesInt64(written))
	return nil
}

// resolveDownloadThumbnailSize validates the --size flag value for
// download-thumbnail, a thin direct wrapper over GET /assets/{id}/thumbnail
// (viewAsset). Only fullsize, preview, and thumbnail are accepted — the
// complete AssetMediaSize enum since Immich v4. "original" is rejected
// because the original is served by the separate GET /assets/{id}/original
// endpoint (assets download-original).
func resolveDownloadThumbnailSize(raw string) (immichapi.AssetMediaSize, error) {
	size := immichapi.AssetMediaSize(raw)
	if size != immichapi.AssetMediaSizeFullsize && size != immichapi.AssetMediaSizePreview && size != immichapi.AssetMediaSizeThumbnail {
		return "", fmt.Errorf("invalid --size %q: must be one of fullsize, preview, thumbnail ('original' is not an AssetMediaSize value — use 'assets download-original' instead)", raw)
	}
	return size, nil
}

// assetsDownloadThumbnailCommand returns the `download-thumbnail` subcommand
// (GET /assets/{id}/thumbnail, operationId viewAsset).
func assetsDownloadThumbnailCommand() *cli.Command {
	return &cli.Command{
		Name:      "download-thumbnail",
		Usage:     "Download thumbnail/preview images for asset files (GET /assets/{id}/thumbnail)",
		ArgsUsage: "[ASSET_ID ...]",
		Flags: []cli.Flag{
			idsFileFlag(),
			&cli.StringFlag{
				Name:  "out-dir",
				Usage: "directory to save downloaded files into (default: current working directory)",
			},
			&cli.StringFlag{
				Name:  "size",
				Usage: "media size: fullsize, preview, or thumbnail (AssetMediaSize; 'original' is not accepted here — use 'assets download-original' instead)",
				Value: string(immichapi.AssetMediaSizePreview),
			},
			&cli.BoolFlag{
				Name:  "edited",
				Usage: "return the edited version of the asset if available",
			},
			&cli.BoolFlag{Name: "quiet", Usage: "disable per-file progress bars on stderr"},
		},
		Action: assetsDownloadThumbnail,
	}
}

func assetsDownloadThumbnail(ctx context.Context, cmd *cli.Command) error {
	ids, err := collectIDs(cmd)
	if err != nil {
		return err
	}

	size, err := resolveDownloadThumbnailSize(cmd.String("size"))
	if err != nil {
		return err
	}

	c, err := newClient(ctx, cmd)
	if err != nil {
		return err
	}

	outDir := cmd.String("out-dir")
	if outDir == "" {
		outDir = "."
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fmt.Errorf("creating output directory %q: %w", outDir, err)
	}

	params := &immichapi.ViewAssetParams{Size: &size}
	if cmd.Bool("edited") {
		edited := true
		params.Edited = &edited
	}

	// Fan out over the single-asset endpoint: continue on per-ID errors and
	// report failures at the end (same convention as assetsDownloadOriginal).
	failures := 0
	quiet := cmd.Bool("quiet")
	for i, id := range ids {
		prog := workflows.NewByteProgress(id.String(), -1, i+1, len(ids), quiet)
		if err := downloadOneThumbnail(ctx, c, id, outDir, params, prog); err != nil {
			fmt.Fprintf(os.Stderr, "Error: asset %s: %v\n", id, err)
			failures++
			continue
		}
	}

	if failures > 0 {
		return fmt.Errorf("%d of %d assets failed", failures, len(ids))
	}
	return nil
}

func downloadOneThumbnail(ctx context.Context, c *client.Client, id openapi_types.UUID, outDir string, params *immichapi.ViewAssetParams, prog *workflows.ByteProgress) error {
	infoResp, err := c.API.GetAssetInfoWithResponse(ctx, id, nil)
	if err == nil {
		err = client.Check(infoResp, http.StatusOK)
	}
	if err != nil {
		return fmt.Errorf("fetching asset info: %w", err)
	}
	baseName := strings.TrimSuffix(infoResp.JSON200.OriginalFileName, filepath.Ext(infoResp.JSON200.OriginalFileName))

	// ViewAsset returns application/octet-stream, so the raw generated
	// method is used (never the buffering ...WithResponse variant).
	resp, err := c.API.ViewAsset(ctx, id, params)
	if err != nil {
		return fmt.Errorf("downloading thumbnail: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("server returned %s (expected 200): %s", resp.Status, strings.TrimSpace(string(body)))
	}

	// Immich's thumbnail/preview image format is a server-side setting, not
	// derived from the original file's own extension, so it must be read
	// from the actual response Content-Type.
	ext := workflows.ExtensionForContentType(resp.Header.Get("Content-Type"))

	idStr := id.String()
	destPath := filepath.Join(outDir, idStr+"_"+baseName+ext)

	if prog != nil {
		prog.Label = baseName + ext
		prog.Total = resp.ContentLength
		if prog.Total <= 0 {
			prog.Total = -1
		}
	}

	f, err := os.Create(destPath)
	if err != nil {
		return fmt.Errorf("creating output file %q: %w", destPath, err)
	}

	var src io.Reader = resp.Body
	if prog != nil {
		src = prog.Wrap(resp.Body)
	}
	written, err := io.Copy(f, src)
	if prog != nil {
		prog.Finish()
	}
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("writing output file %q: %w", destPath, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("closing output file %q: %w", destPath, err)
	}

	fmt.Printf("Saved %s (%s)\n", destPath, formatBytesInt64(written))
	return nil
}

// formatBytesInt64 renders a byte count human-readably.
func formatBytesInt64(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
