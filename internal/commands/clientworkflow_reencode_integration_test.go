//go:build integration

// Staging roundtrip for `client-workflow reencode-no-thumbnail`. Mutates the
// staging server and cleans up after itself; run it with:
//
//	go test -tags integration ./internal/commands/ -run Reencode
package commands

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/dhcgn/immich-admin-cli/internal/client"
	"github.com/dhcgn/immich-admin-cli/internal/immichapi"
	"github.com/dhcgn/immich-admin-cli/internal/workflows"
)

// jpegWithoutQuantTables returns a JPEG whose DQT segment is cut out: Go's
// image/jpeg still decodes it, Immich's decoder rejects it ("Quantization
// table with index 0 not found"), so it never gets a thumbhash. comment is
// embedded as a COM segment to keep every run's checksum unique.
func jpegWithoutQuantTables(t *testing.T, comment string) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 64, 64)), nil); err != nil {
		t.Fatal(err)
	}
	enc := buf.Bytes()
	if enc[2] != 0xFF || enc[3] != 0xDB {
		t.Fatalf("expected DQT right after SOI, got % X", enc[2:4])
	}
	dqtLen := int(enc[4])<<8 | int(enc[5])
	out := []byte{0xFF, 0xD8, 0xFF, 0xFE, 0, byte(len(comment) + 2)}
	out = append(out, comment...)
	return append(out, enc[4+dqtLen:]...)
}

func TestReencodeNoThumbnailRoundtripIntegration(t *testing.T) {
	c := stagingTestClient(t)
	ctx := context.Background()

	const name = "staging reencode test.jpg"
	unique := uuid.NewString()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, jpegWithoutQuantTables(t, unique), 0o600); err != nil {
		t.Fatal(err)
	}

	var created []openapi_types.UUID
	t.Cleanup(func() {
		if len(created) == 0 {
			return
		}
		force := true
		resp, err := c.API.DeleteAssetsWithResponse(ctx, immichapi.AssetBulkDeleteDto{Ids: created, Force: &force})
		if err == nil {
			err = client.Check(resp, http.StatusNoContent)
		}
		if err != nil {
			t.Errorf("cleanup: deleting %v: %v", created, err)
		}
	})

	oldID, err := workflows.UploadAssetFile(ctx, c, path, workflows.UploadOptions{})
	if err != nil {
		t.Fatalf("uploading fixture: %v", err)
	}
	created = append(created, oldID)

	tags, err := c.API.UpsertTagsWithResponse(ctx, immichapi.TagUpsertDto{Tags: []string{"reencode-test-" + unique}})
	if err == nil {
		err = client.Check(tags, http.StatusOK)
	}
	if err != nil {
		t.Fatalf("creating tag: %v", err)
	}
	tagID := (*tags.JSON200)[0].Id
	t.Cleanup(func() {
		resp, err := c.API.DeleteTagWithResponse(ctx, tagID)
		if err == nil {
			err = client.Check(resp, http.StatusNoContent)
		}
		if err != nil {
			t.Errorf("cleanup: deleting tag %s: %v", tagID, err)
		}
	})
	tagged, err := c.API.TagAssetsWithResponse(ctx, tagID, immichapi.BulkIdsDto{Ids: []openapi_types.UUID{oldID}})
	if err == nil {
		err = client.Check(tagged, http.StatusOK)
	}
	if err != nil {
		t.Fatalf("tagging fixture: %v", err)
	}

	opts := workflows.ReencodeOptions{Quality: 95, TempDir: t.TempDir(), DryRun: true}
	if r := workflows.ReencodeNoThumbnail(ctx, c, oldID, opts); r.Outcome != workflows.ReencodeOutcomeReencodable || r.NewAssetID != "" {
		t.Fatalf("dry-run result = %+v, want reencodable without new asset", r)
	}

	opts.DryRun = false
	r := workflows.ReencodeNoThumbnail(ctx, c, oldID, opts)
	if r.Outcome != workflows.ReencodeOutcomeReencoded {
		t.Fatalf("result = %+v, want reencoded", r)
	}
	newID := uuid.MustParse(r.NewAssetID)
	created = append(created, newID)

	getInfo := func(id openapi_types.UUID) *immichapi.AssetResponseDto {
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

	if !getInfo(oldID).IsTrashed {
		t.Error("original is not in the trash")
	}
	info := getInfo(newID)
	if info.OriginalFileName != name {
		t.Errorf("originalFileName = %q, want %q", info.OriginalFileName, name)
	}

	// Thumbnail generation is asynchronous.
	deadline := time.Now().Add(60 * time.Second)
	for info.Thumbhash == nil || *info.Thumbhash == "" {
		if time.Now().After(deadline) {
			t.Fatal("new asset still has no thumbhash after 60s")
		}
		time.Sleep(2 * time.Second)
		info = getInfo(newID)
	}
	// After the server-side jobs, so a metadata job wiping tags is caught too.
	assertStagingTags(t, ctx, c, newID, "reencode-test-"+unique, workflows.ReencodeNoThumbnailTag)

	if r := workflows.ReencodeNoThumbnail(ctx, c, newID, opts); r.Outcome != workflows.ReencodeOutcomeSkipped {
		t.Errorf("rerun on healthy asset = %+v, want skipped", r)
	}
}
