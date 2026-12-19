package commands

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/dhcgn/immich-admin-cli/internal/immichapi"
	"github.com/dhcgn/immich-admin-cli/internal/workflows"
)

func testAlbum(name string) immichapi.AlbumResponseDto {
	return immichapi.AlbumResponseDto{Id: openapi_types.UUID(uuid.New()), AlbumName: name, AssetCount: 1}
}

func albumNames(albums []immichapi.AlbumResponseDto) []string {
	out := make([]string, 0, len(albums))
	for _, a := range albums {
		out = append(out, a.AlbumName)
	}
	return out
}

func TestSelectAlbumsInteractively(t *testing.T) {
	user := immichapi.UserResponseDto{Id: openapi_types.UUID(uuid.New()), Name: new("Julia"), Email: "julia@example.com"}

	alreadyShared := testAlbum("Already Shared")
	alreadyShared.AlbumUsers = []immichapi.AlbumUserResponseDto{
		{User: user, Role: immichapi.AlbumUserRoleViewer},
	}

	albums := []immichapi.AlbumResponseDto{
		testAlbum("Amy's Wedding"),
		testAlbum("Amelia Birthday"),
		alreadyShared,
		testAlbum("Work Trip"),
	}

	tests := []struct {
		name   string
		answer string // one line per prompted (non-already-shared) album
		want   []string
	}{
		{
			name:   "all yes",
			answer: "y\ny\ny\n",
			want:   []string{"Amy's Wedding", "Amelia Birthday", "Already Shared", "Work Trip"},
		},
		{
			name:   "all no",
			answer: "n\nn\nn\n",
			want:   []string{"Already Shared"},
		},
		{
			name:   "mixed answers",
			answer: "y\nn\nyes\n",
			want:   []string{"Amy's Wedding", "Already Shared", "Work Trip"},
		},
		{
			name:   "empty line treated as no",
			answer: "\n\n\n",
			want:   []string{"Already Shared"},
		},
		{
			name:   "EOF stops asking and skips all remaining albums",
			answer: "y\n",
			want:   []string{"Amy's Wedding"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := strings.NewReader(tc.answer)
			var out bytes.Buffer

			got := selectAlbumsInteractively(in, &out, albums, user, immichapi.AlbumUserRoleViewer)
			if !reflect.DeepEqual(albumNames(got), tc.want) {
				t.Errorf("selectAlbumsInteractively() = %v, want %v", albumNames(got), tc.want)
			}

			// Already-shared albums must never be prompted for.
			if strings.Contains(out.String(), "Already Shared") {
				t.Errorf("prompted for already-shared album, output: %q", out.String())
			}
		})
	}
}

func TestSelectAlbumsInteractivelyNoAlbums(t *testing.T) {
	user := immichapi.UserResponseDto{Id: openapi_types.UUID(uuid.New()), Name: new("Julia")}
	var out bytes.Buffer

	got := selectAlbumsInteractively(strings.NewReader(""), &out, nil, user, immichapi.AlbumUserRoleViewer)
	if len(got) != 0 {
		t.Errorf("expected no albums selected, got %v", got)
	}
	if out.Len() != 0 {
		t.Errorf("expected no prompts printed, got %q", out.String())
	}
}

func testDateCheck(albumName string, kind workflows.PatternKind, mismatchCount int) workflows.AlbumDateCheck {
	var mismatches []immichapi.AssetResponseDto
	for range mismatchCount {
		mismatches = append(mismatches, immichapi.AssetResponseDto{Id: openapi_types.UUID(uuid.New())})
	}
	return workflows.AlbumDateCheck{
		Album:      immichapi.AlbumResponseDto{Id: openapi_types.UUID(uuid.New()), AlbumName: albumName},
		Pattern:    workflows.AlbumDatePattern{Kind: kind, From: time.Date(2025, 7, 4, 0, 0, 0, 0, time.UTC), To: time.Date(2025, 7, 5, 0, 0, 0, 0, time.UTC)},
		Mismatches: mismatches,
	}
}

func TestReviewAndFixAlbumDatesInteractively(t *testing.T) {
	clean := testDateCheck("Clean Album", workflows.PatternDay, 0)
	yearOnly := testDateCheck("2010 USA", workflows.PatternYear, 2)
	first := testDateCheck("First", workflows.PatternDay, 3)
	second := testDateCheck("Second", workflows.PatternDay, 1)

	tests := []struct {
		name      string
		answer    string
		wantFixed []string // album names actually passed to fix, in order
	}{
		{name: "all yes", answer: "y\ny\n", wantFixed: []string{"First", "Second"}},
		{name: "all no", answer: "n\nn\n", wantFixed: nil},
		{name: "mixed", answer: "y\nn\n", wantFixed: []string{"First"}},
		{name: "empty line treated as no", answer: "\n\n", wantFixed: nil},
		{name: "EOF stops asking and fixes nothing more", answer: "y\n", wantFixed: []string{"First"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			checks := []workflows.AlbumDateCheck{clean, yearOnly, first, second}
			in := strings.NewReader(tc.answer)
			var out bytes.Buffer
			var fixedAlbums []string

			fix := func(_ context.Context, checks []workflows.AlbumDateCheck, _ workflows.FixAlbumDatesOptions) error {
				for _, c := range checks {
					fixedAlbums = append(fixedAlbums, c.Album.AlbumName)
				}
				return nil
			}

			err := reviewAndFixAlbumDatesInteractively(context.Background(), in, &out, checks, "https://example.com", workflows.FixAlbumDatesOptions{OffsetDays: 2}, fix)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(fixedAlbums, tc.wantFixed) {
				t.Errorf("fixed albums = %v, want %v", fixedAlbums, tc.wantFixed)
			}

			// A zero-mismatch album is never shown at all.
			if strings.Contains(out.String(), "Clean Album") {
				t.Errorf("printed a zero-mismatch album, output: %q", out.String())
			}
			// A year-only album is shown (report only) but never prompted or fixed.
			if !strings.Contains(out.String(), "2010 USA") {
				t.Errorf("expected report-only year album to still be shown, output: %q", out.String())
			}
			if strings.Contains(out.String(), `in "2010 USA"`) {
				t.Errorf("prompted for a year-only (report-only) album, output: %q", out.String())
			}
			// Each shown day-precision asset line includes its new date.
			if strings.Contains(out.String(), "First") && !strings.Contains(out.String(), "->") {
				t.Errorf("expected the new date to be shown alongside the old one, output: %q", out.String())
			}
		})
	}
}

func TestReviewAndFixAlbumDatesInteractivelyContinuesAfterFixError(t *testing.T) {
	first := testDateCheck("First", workflows.PatternDay, 1)
	second := testDateCheck("Second", workflows.PatternDay, 1)
	checks := []workflows.AlbumDateCheck{first, second}

	fix := func(_ context.Context, checks []workflows.AlbumDateCheck, _ workflows.FixAlbumDatesOptions) error {
		if checks[0].Album.AlbumName == "First" {
			return fmt.Errorf("boom")
		}
		return nil
	}

	var out bytes.Buffer
	err := reviewAndFixAlbumDatesInteractively(context.Background(), strings.NewReader("y\ny\n"), &out, checks, "https://example.com", workflows.FixAlbumDatesOptions{}, fix)
	if err == nil {
		t.Fatal("expected a summary error when one album fails to fix, got nil")
	}
	if !strings.Contains(out.String(), "Second") {
		t.Errorf("expected review to continue to the next album after a failure, output: %q", out.String())
	}
}

func TestFixableCount(t *testing.T) {
	checks := []workflows.AlbumDateCheck{
		testDateCheck("Day", workflows.PatternDay, 3),
		testDateCheck("Year", workflows.PatternYear, 5),
		testDateCheck("Clean", workflows.PatternDay, 0),
	}
	if got := fixableCount(checks); got != 3 {
		t.Errorf("fixableCount() = %d, want 3 (year-precision mismatches don't count)", got)
	}
}

func TestValidateAlbumIDNameFlags(t *testing.T) {
	tests := []struct {
		name      string
		albumID   string
		albumName string
		wantErr   bool
	}{
		{name: "only id", albumID: "some-id", wantErr: false},
		{name: "only name", albumName: "Vacation", wantErr: false},
		{name: "neither", wantErr: true},
		{name: "both", albumID: "some-id", albumName: "Vacation", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateAlbumIDNameFlags(tc.albumID, tc.albumName)
			if (err != nil) != tc.wantErr {
				t.Errorf("validateAlbumIDNameFlags(%q, %q) error = %v, wantErr %v", tc.albumID, tc.albumName, err, tc.wantErr)
			}
		})
	}
}

func TestResolveDownloadAlbumSize(t *testing.T) {
	tests := []struct {
		raw     string
		want    workflows.DownloadSize
		wantErr bool
	}{
		{raw: "original", want: workflows.DownloadSizeOriginal},
		{raw: "thumbnail", want: workflows.DownloadSizeThumbnail},
		{raw: "preview", want: workflows.DownloadSizePreview},
		{raw: "fullsize", want: workflows.DownloadSizeFullsize},
		{raw: "", wantErr: true},
		{raw: "bogus", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := resolveDownloadAlbumSize(tc.raw)
			if (err != nil) != tc.wantErr {
				t.Fatalf("resolveDownloadAlbumSize(%q) error = %v, wantErr %v", tc.raw, err, tc.wantErr)
			}
			if err == nil && got != tc.want {
				t.Errorf("resolveDownloadAlbumSize(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestValidateResizeFlags(t *testing.T) {
	tests := []struct {
		name                            string
		enabled                         bool
		widthSet, heightSet, qualitySet bool
		width, height, quality          int
		wantErr                         bool
	}{
		{name: "disabled, nothing set", enabled: false, wantErr: false},
		{name: "disabled, width set", enabled: false, widthSet: true, width: 800, wantErr: true},
		{name: "disabled, height set", enabled: false, heightSet: true, height: 600, wantErr: true},
		{name: "disabled, quality set", enabled: false, qualitySet: true, quality: 70, wantErr: true},
		{name: "enabled, defaults", enabled: true, quality: 85, wantErr: false},
		{name: "enabled, width and height", enabled: true, width: 800, height: 600, quality: 85, wantErr: false},
		{name: "enabled, negative width", enabled: true, width: -1, quality: 85, wantErr: true},
		{name: "enabled, negative height", enabled: true, height: -1, quality: 85, wantErr: true},
		{name: "enabled, quality too low", enabled: true, quality: 0, wantErr: true},
		{name: "enabled, quality too high", enabled: true, quality: 101, wantErr: true},
		{name: "enabled, quality at bounds", enabled: true, quality: 1, wantErr: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateResizeFlags(tc.enabled, tc.widthSet, tc.heightSet, tc.qualitySet, tc.width, tc.height, tc.quality)
			if (err != nil) != tc.wantErr {
				t.Errorf("validateResizeFlags(%+v) error = %v, wantErr %v", tc, err, tc.wantErr)
			}
		})
	}
}

func TestValidateResizeVideoPreset(t *testing.T) {
	tests := []struct {
		raw     string
		wantErr bool
	}{
		{raw: "", wantErr: false},
		{raw: workflows.ResizeVideoPreset1080pWebFriendly, wantErr: false},
		{raw: "bogus-preset", wantErr: true},
		{raw: "1080p-web-friendly ", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			err := validateResizeVideoPreset(tc.raw)
			if (err != nil) != tc.wantErr {
				t.Errorf("validateResizeVideoPreset(%q) error = %v, wantErr %v", tc.raw, err, tc.wantErr)
			}
		})
	}
}

func TestPrintDownloadSizePlan(t *testing.T) {
	tests := []struct {
		name     string
		opts     workflows.DownloadAlbumOptions
		want     []string
		dontWant []string
	}{
		{
			name: "preview only, no resize",
			opts: workflows.DownloadAlbumOptions{Size: workflows.DownloadSizePreview},
			want: []string{"--size preview for photo/other assets", "videos: downloaded as a static preview image (--size preview)"},
		},
		{
			name:     "original size, no resize: no video caveat needed",
			opts:     workflows.DownloadAlbumOptions{Size: workflows.DownloadSizeOriginal},
			want:     []string{"--size original for photo/other assets"},
			dontWant: []string{"videos:"},
		},
		{
			name: "preview + resize-video-preset: videos always go original+transcode",
			opts: workflows.DownloadAlbumOptions{Size: workflows.DownloadSizePreview, ResizeVideo: workflows.ResizeVideoOptions{Enabled: true, Preset: workflows.ResizeVideoPreset1080pWebFriendly}},
			want: []string{"--size preview for photo/other assets", "videos: downloaded as original and re-encoded to MP4 via --resize-video-preset 1080p-web-friendly"},
		},
		{
			name: "resize enabled",
			opts: workflows.DownloadAlbumOptions{Size: workflows.DownloadSizePreview, Resize: workflows.ResizeOptions{Enabled: true, Quality: 80}},
			want: []string{"images: re-encoded to JPEG via --resize (quality 80)"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			oldStdout := os.Stdout
			r, w, _ := os.Pipe()
			os.Stdout = w
			printDownloadSizePlan(tc.opts)
			if err := w.Close(); err != nil {
				t.Fatalf("closing pipe writer: %v", err)
			}
			os.Stdout = oldStdout
			if _, err := buf.ReadFrom(r); err != nil {
				t.Fatalf("reading captured output: %v", err)
			}
			out := buf.String()

			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("printDownloadSizePlan(%+v) output missing %q, got: %q", tc.opts, want, out)
				}
			}
			for _, dontWant := range tc.dontWant {
				if strings.Contains(out, dontWant) {
					t.Errorf("printDownloadSizePlan(%+v) output should not contain %q, got: %q", tc.opts, dontWant, out)
				}
			}
		})
	}
}

func TestPrintDownloadAlbumSyncPlan(t *testing.T) {
	album := testAlbum("Vacation")
	plan := workflows.SyncPlan{
		Additions: []immichapi.AssetResponseDto{{Id: openapi_types.UUID(uuid.New()), OriginalFileName: "new.jpg"}},
		Updates:   []immichapi.AssetResponseDto{{Id: openapi_types.UUID(uuid.New()), OriginalFileName: "changed.jpg"}},
		Removals:  []workflows.ManifestRemoval{{AssetID: "gone-id", FileName: "gone.jpg"}},
	}

	var buf bytes.Buffer
	oldStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	printDownloadAlbumSyncPlan(album, plan)
	if err := w.Close(); err != nil {
		t.Fatalf("closing pipe writer: %v", err)
	}
	os.Stdout = oldStdout
	if _, err := buf.ReadFrom(r); err != nil {
		t.Fatalf("reading captured output: %v", err)
	}
	out := buf.String()

	for _, want := range []string{"1 to add", "1 to update", "1 to remove", "new.jpg", "changed.jpg", "gone.jpg"} {
		if !strings.Contains(out, want) {
			t.Errorf("printDownloadAlbumSyncPlan() output missing %q, got: %q", want, out)
		}
	}
}
