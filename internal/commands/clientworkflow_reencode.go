package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"
	"github.com/urfave/cli/v3"

	"github.com/dhcgn/immich-admin-cli/internal/workflows"
)

func reencodeNoThumbnailCommand() *cli.Command {
	return &cli.Command{
		Name:      "reencode-no-thumbnail",
		Usage:     "Re-encode JPEGs that Immich cannot decode (no thumbhash) with Go's tolerant decoder and re-import them, keeping metadata",
		ArgsUsage: "[ASSET_ID ...]",
		Description: "Some mildly damaged JPEGs never get a thumbnail/thumbhash because Immich's strict decoder " +
			"(libvips + jpegli) fails, e.g. \"Failed to decode DCT block\" or \"Quantization table with index 0 " +
			"not found\" — repair-assets --mode marker does not help as SOI/EOI are present. Go's image/jpeg is " +
			"more tolerant and decodes many of them.\n\n" +
			"Per asset: download the original → decode with Go image/jpeg → re-encode at --quality (EXIF, XMP, " +
			"ICC profile and comments are carried over) → decode the result again as a self-check → re-import via " +
			"the replace-asset flow (upload under the original's exact file name → checksum verify → copy metadata " +
			"(albums, favorite, shared links, sidecar, stack) → copy tags and add the tag " + workflows.ReencodeNoThumbnailTag + " → remove original, to trash by default).\n\n" +
			"Re-encoding is lossy (one extra JPEG generation). Assets that already have a thumbhash, are not JPEGs, " +
			"or that Go cannot decode either (bad Huffman code, bad RST marker, 0-byte file, …) are reported as " +
			"skipped and left untouched. --dry-run still downloads and decodes, so it reports exactly which assets " +
			"are re-encodable without changing anything.\n\n" +
			"Provide assets as IDs (positional and/or --ids-file) OR via --check-all-assets OR --album-id/--album-name " +
			"(both scan IMAGE assets without thumbhash). Afterwards, find-no-thumbhash should no longer list them " +
			"once Immich has processed the new assets.",
		Flags: []cli.Flag{
			idsFileFlag(),
			&cli.BoolFlag{
				Name:  "check-all-assets",
				Usage: "re-encode every IMAGE asset with no thumbhash (cannot be combined with other asset sources)",
			},
			&cli.StringFlag{
				Name:  "album-id",
				Usage: "re-encode every IMAGE asset with no thumbhash in this album `UUID`",
			},
			&cli.StringFlag{
				Name:  "album-name",
				Usage: "like --album-id, but select the album by exact `NAME`",
			},
			&cli.IntFlag{
				Name:  "quality",
				Usage: "JPEG quality of the re-encoded file (1-100)",
				Value: 95,
			},
			&cli.BoolFlag{
				Name:  "keep-original",
				Usage: "re-encode and re-import but keep the original asset instead of removing it",
			},
			&cli.BoolFlag{
				Name:  "force",
				Usage: "permanently delete the original asset instead of moving it to trash",
			},
			&cli.IntFlag{
				Name:  "page-size",
				Usage: "number of assets per API page when scanning (max 1000)",
				Value: 250,
			},
			&cli.BoolFlag{
				Name:  "json",
				Usage: "print one JSON result per asset (assetId, originalFileName, outcome reencoded|reencodable|skipped|error, newAssetId, reason) to stdout; logs go to stderr",
			},
			&cli.BoolFlag{
				Name:  "dry-run",
				Usage: "download and decode to report which assets are re-encodable, without uploading or removing anything",
			},
			&cli.BoolFlag{
				Name:  "yes",
				Usage: "skip the confirmation prompt before removing original assets",
			},
		},
		Action: clientWorkflowReencodeNoThumbnail,
	}
}

func clientWorkflowReencodeNoThumbnail(ctx context.Context, cmd *cli.Command) error {
	quality := cmd.Int("quality")
	if quality < 1 || quality > 100 {
		return fmt.Errorf("invalid --quality %d: must be 1-100", quality)
	}
	checkAll := cmd.Bool("check-all-assets")
	albumIDStr, albumName := cmd.String("album-id"), cmd.String("album-name")
	dryRun, keepOriginal, force, yes := cmd.Bool("dry-run"), cmd.Bool("keep-original"), cmd.Bool("force"), cmd.Bool("yes")
	jsonOut := cmd.Bool("json")

	var out io.Writer = os.Stdout
	if jsonOut {
		out = os.Stderr
	}

	hasExplicit := cmd.Args().Len() > 0 || cmd.String("ids-file") != ""
	hasAlbum := albumIDStr != "" || albumName != ""
	sources := 0
	for _, on := range []bool{hasExplicit, checkAll, hasAlbum} {
		if on {
			sources++
		}
	}
	if sources != 1 || (albumIDStr != "" && albumName != "") {
		return fmt.Errorf("choose exactly one asset source: asset IDs / --ids-file, --check-all-assets, --album-id, or --album-name")
	}

	c, err := newClient(ctx, cmd)
	if err != nil {
		return err
	}

	var ids []openapi_types.UUID
	scan := workflows.FindNoThumbhashOptions{PageSize: cmd.Int("page-size"), Type: "IMAGE"}
	switch {
	case hasExplicit:
		ids, err = collectIDs(cmd)
	case hasAlbum:
		var albumID *openapi_types.UUID
		if albumIDStr != "" {
			id, perr := uuid.Parse(albumIDStr)
			if perr != nil {
				return fmt.Errorf("invalid --album-id %q: %w", albumIDStr, perr)
			}
			albumID = &id
		}
		album, aerr := resolveDownloadAlbum(ctx, c, albumID, albumName, yes)
		if aerr != nil {
			return aerr
		}
		_, _ = fmt.Fprintf(out, "Album %q (%d asset(s)); scanning for IMAGE assets without thumbhash...\n", album.AlbumName, album.AssetCount)
		scan.AlbumIDs = []openapi_types.UUID{album.Id}
		ids, err = repairScanNoThumbhash(ctx, c, scan)
	default:
		ids, err = repairScanNoThumbhash(ctx, c, scan)
	}
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		_, _ = fmt.Fprintln(out, "No assets to re-encode.")
		if jsonOut {
			fmt.Println("[]")
		}
		return nil
	}

	if !keepOriginal && !dryRun && !yes {
		disposition := "moved to trash"
		if force {
			disposition = "permanently deleted"
		}
		_, _ = fmt.Fprintf(out, "This will try to re-encode %d asset(s); each original will be %s once its re-encoded replacement is uploaded and verified.\nProceed? [y/N]: ", len(ids), disposition)
		if !confirm(os.Stdin) {
			_, _ = fmt.Fprintln(out, "Aborted.")
			return nil
		}
	}

	tempDir, err := os.MkdirTemp("", "immich-reencode-*")
	if err != nil {
		return fmt.Errorf("creating temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tempDir) }()

	opts := workflows.ReencodeOptions{
		Quality: quality, DryRun: dryRun, Force: force, KeepOriginal: keepOriginal,
		TempDir: tempDir, Out: out,
	}
	results := make([]workflows.ReencodeResult, 0, len(ids))
	counts := map[string]int{}
	runErr := workflows.RunBatch(ids,
		func(id openapi_types.UUID) string { return id.String() },
		func(id openapi_types.UUID) error {
			r := workflows.ReencodeNoThumbnail(ctx, c, id, opts)
			results = append(results, r)
			counts[r.Outcome]++
			if r.Outcome == workflows.ReencodeOutcomeError {
				return fmt.Errorf("%s", r.Reason)
			}
			return nil
		},
	)

	done := workflows.ReencodeOutcomeReencoded
	if dryRun {
		done = workflows.ReencodeOutcomeReencodable
	}
	_, _ = fmt.Fprintf(out, "\nSummary: %s=%d skipped=%d error=%d (of %d)\n",
		done, counts[done], counts[workflows.ReencodeOutcomeSkipped], counts[workflows.ReencodeOutcomeError], len(ids))

	if jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(results); err != nil {
			return err
		}
	}
	return runErr
}
