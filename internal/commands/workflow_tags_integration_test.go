//go:build integration

// Staging roundtrips for the "immich-admin-cli/<workflow>" marker tags that
// asset-changing workflows add. Mutates the staging server and cleans up its
// assets and albums (the marker tags themselves stay); run it with:
//
//	go test -tags integration ./internal/commands/ -run MarkerTag
package commands

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/dhcgn/immich-admin-cli/internal/client"
	"github.com/dhcgn/immich-admin-cli/internal/immichapi"
	"github.com/dhcgn/immich-admin-cli/internal/workflows"
)

func stagingAssetInfo(t *testing.T, ctx context.Context, c *client.Client, id openapi_types.UUID) *immichapi.AssetResponseDto {
	t.Helper()
	resp, err := c.API.GetAssetInfoWithResponse(ctx, id, nil)
	if err == nil {
		err = client.Check(resp, http.StatusOK)
	}
	if err != nil {
		t.Fatalf("GetAssetInfo(%s): %v", id, err)
	}
	return resp.JSON200
}

// assertStagingTags checks that the asset ends up with exactly the given tags.
// Immich's metadata job replaces an asset's tags with the ones it read from the
// sidecar, so a just-added tag can vanish until the sidecar is rewritten: let
// the jobs run first, then poll.
func assertStagingTags(t *testing.T, ctx context.Context, c *client.Client, id openapi_types.UUID, want ...string) {
	t.Helper()
	slices.Sort(want)
	deadline := time.Now().Add(30 * time.Second)
	for {
		time.Sleep(2 * time.Second)
		var got []string
		if tags := stagingAssetInfo(t, ctx, c, id).Tags; tags != nil {
			for _, tg := range *tags {
				got = append(got, tg.Value)
			}
		}
		slices.Sort(got)
		if slices.Equal(got, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("asset %s: tags = %q, want %q", id, got, want)
			return
		}
	}
}

func deleteStagingAssetOnCleanup(t *testing.T, ctx context.Context, c *client.Client, id openapi_types.UUID) {
	t.Helper()
	t.Cleanup(func() {
		force := true
		resp, err := c.API.DeleteAssetsWithResponse(ctx, immichapi.AssetBulkDeleteDto{Ids: []openapi_types.UUID{id}, Force: &force})
		if err == nil {
			err = client.Check(resp, http.StatusNoContent)
		}
		if err != nil {
			t.Errorf("cleanup: deleting asset %s: %v", id, err)
		}
	})
}

// repair-assets, then replace-asset on the result: both markers must add up,
// and the repaired asset must keep its file name.
func TestMarkerTagRepairThenReplaceIntegration(t *testing.T) {
	c := stagingTestClient(t)
	ctx := context.Background()

	// JPEG without its EOI marker; time-based pixels keep the checksum unique.
	var buf bytes.Buffer
	n := time.Now().UnixNano()
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for i := range img.Pix {
		img.Pix[i] = byte(n >> (i % 8 * 8))
	}
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("marker-tag-%d.jpg", n)
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, buf.Bytes()[:buf.Len()-2], 0o600); err != nil {
		t.Fatal(err)
	}
	brokenID, err := workflows.UploadAssetFile(ctx, c, path, workflows.UploadOptions{})
	if err != nil {
		t.Fatalf("uploading fixture: %v", err)
	}
	deleteStagingAssetOnCleanup(t, ctx, c, brokenID)

	outcome, err := workflows.RepairAsset(ctx, c, brokenID, workflows.RepairAssetsOptions{Mode: workflows.RepairModeMarker, TempDir: t.TempDir()})
	if err != nil || outcome != workflows.OutcomeRepaired {
		t.Fatalf("RepairAsset = %q, %v; want repaired", outcome, err)
	}

	// RepairAsset does not return the new ID: find it by its kept file name.
	resp, err := c.API.SearchAssetsWithResponse(ctx, &immichapi.SearchAssetsParams{}, immichapi.MetadataSearchDto{OriginalFileName: &name})
	if err == nil {
		err = client.Check(resp, http.StatusOK)
	}
	if err != nil {
		t.Fatalf("searching repaired asset: %v", err)
	}
	var repairedID openapi_types.UUID
	for _, a := range resp.JSON200.Assets.Items {
		if a.Id != brokenID && a.OriginalFileName == name {
			repairedID = a.Id
		}
	}
	if repairedID == (openapi_types.UUID{}) {
		t.Fatalf("no repaired asset named %q found", name)
	}
	deleteStagingAssetOnCleanup(t, ctx, c, repairedID)
	assertStagingTags(t, ctx, c, repairedID, workflows.RepairAssetsTag)

	newFile := filepath.Join(t.TempDir(), "marker-tag-replacement.png")
	writeRandomPNG(t, newFile)
	newID, err := workflows.ReplaceAsset(ctx, c, workflows.ReplacePair{AssetID: repairedID, NewFilePath: newFile}, workflows.ReplaceAssetOptions{RollbackOnFailure: true})
	if err != nil {
		t.Fatalf("ReplaceAsset: %v", err)
	}
	deleteStagingAssetOnCleanup(t, ctx, c, newID)
	assertStagingTags(t, ctx, c, newID, workflows.RepairAssetsTag, workflows.ReplaceAssetTag)
}

func TestMarkerTagFixAlbumDatesIntegration(t *testing.T) {
	c := stagingTestClient(t)
	ctx := context.Background()

	id := uploadStagingAsset(t, ctx, c) // dated today (file mtime)
	albumID := createStagingAlbum(t, ctx, c, fmt.Sprintf("2003-05-17 marker tag test %d", time.Now().UnixNano()))
	add, err := c.API.AddAssetsToAlbumWithResponse(ctx, albumID, immichapi.BulkIdsDto{Ids: []openapi_types.UUID{id}})
	if err == nil {
		err = client.Check(add, http.StatusOK)
	}
	if err != nil {
		t.Fatalf("adding asset to album: %v", err)
	}

	opts := workflows.FixAlbumDatesOptions{OffsetDays: workflows.DefaultOffsetDays}
	checks, err := workflows.CheckAlbumDates(ctx, c, opts)
	if err != nil {
		t.Fatalf("CheckAlbumDates: %v", err)
	}
	// Only ever touch this test's own album.
	checks = slices.DeleteFunc(checks, func(ch workflows.AlbumDateCheck) bool { return ch.Album.Id != albumID })
	if len(checks) != 1 || len(checks[0].Mismatches) != 1 {
		t.Fatalf("checks = %+v, want the test album with one mismatch", checks)
	}

	opts.DryRun = true
	if err := workflows.FixAlbumDates(ctx, c, checks, opts); err != nil {
		t.Fatalf("FixAlbumDates dry-run: %v", err)
	}
	assertStagingTags(t, ctx, c, id)

	opts.DryRun = false
	if err := workflows.FixAlbumDates(ctx, c, checks, opts); err != nil {
		t.Fatalf("FixAlbumDates: %v", err)
	}

	// The date lands via a server-side metadata job; check the tag after it.
	deadline := time.Now().Add(30 * time.Second)
	for stagingAssetInfo(t, ctx, c, id).LocalDateTime.Year() != 2003 {
		if time.Now().After(deadline) {
			t.Fatal("asset date was not changed to 2003 within 30s")
		}
		time.Sleep(2 * time.Second)
	}
	assertStagingTags(t, ctx, c, id, workflows.FixAlbumDatesTag)
}
