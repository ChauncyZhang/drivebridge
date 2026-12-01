package history

import (
	"bufio"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/lib/diskusage"
	"github.com/stretchr/testify/require"
)

const (
	scaleVersions = 20000
	scaleBodySize = 320000
	scaleSource   = "141f1665-c16f-4b53-b06e-7a67362fbc25"
	scaleMount    = model.MountID("84b9b386-f2b4-4d4e-95e8-fc79d1faa90c")
	scaleProfile  = model.ProfileID("dcc62052-8808-4c38-baca-01d7f8772be1")
	scaleEntry    = model.EntryID("a30c2d84-34d4-43d5-b9e7-31892f9cee3d")
	scaleIdentity = "drivebridge-scale-production-history-fixture"
	scaleRootEnv  = "DRIVEBRIDGE_HISTORY_SCALE_ROOT"
)

type scaleCorpus struct {
	Versions     int    `json:"versions"`
	Recent       int    `json:"recent"`
	PayloadBytes int64  `json:"payload_bytes"`
	PackBytes    int64  `json:"pack_bytes"`
	Head         string `json:"head"`
}

func scaleOptions(root string) Options {
	return Options{Dir: filepath.Join(root, "history"), ProtectionDomain: filepath.Join(root, "domain"),
		ProfileID: scaleProfile, IdentityHash: scaleIdentity, GitExecutable: os.Getenv("DRIVEBRIDGE_TEST_GIT")}
}

// Use exactly the same archived Version, ref, watermarks and Git tree format.
// Bulk import streams real unique bytes through Git to avoid a second corpus
// of local draft files and one external process per workflow metadata object.
func writeScaleHistory(ctx context.Context, r *Repository, output io.Writer, total, recent int, at time.Time) error {
	writer := bufio.NewWriterSize(output, 4<<20)
	write := func(raw []byte) {
		_, _ = writer.Write(raw)
		_ = writer.WriteByte('\n')
	}
	data := func(raw []byte) {
		fmt.Fprintf(writer, "data %d\n", len(raw))
		write(raw)
	}
	role := sha256.Sum256([]byte("local"))
	entryPath := fmt.Sprintf("entries/%s/%s", scaleEntry, scaleMount)
	bodyPath := entryPath + "/body-" + hex.EncodeToString(role[:])
	content := make([]byte, scaleBodySize)
	seen := make(map[[sha256.Size]byte]bool, total)
	for seq := 1; seq <= total; seq++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		var seed [32]byte
		binary.LittleEndian.PutUint64(seed[:], uint64(seq))
		random := rand.NewChaCha8(seed)
		_, _ = random.Read(content)
		digest := sha256.Sum256(content)
		if seen[digest] {
			return ErrIntegrity
		}
		seen[digest] = true
		object := sha1.New()
		fmt.Fprintf(object, "blob %d\x00", len(content))
		_, _ = object.Write(content)
		contentSHA := hex.EncodeToString(digest[:])
		ref := Ref{OID: hex.EncodeToString(object.Sum(nil)), SHA256: contentSHA, Size: int64(len(content))}
		recorded := at.Add(-70 * 24 * time.Hour).Add(time.Duration(seq) * time.Second)
		if seq > total-recent {
			recorded = at.Add(-24 * time.Hour).Add(time.Duration(seq-(total-recent)) * time.Second)
		}
		id := fmt.Sprintf("%s:%d", scaleSource, seq)
		entry := model.Entry{ID: scaleEntry, ProfileID: scaleProfile, MountID: scaleMount,
			Remote: "scale-history.bin", Kind: model.KindFile}
		version := Version{ID: id, Order: uint64(seq), RecordedAt: recorded,
			Event: model.HistoryEvent{ID: id, Source: scaleSource, Sequence: uint64(seq), ProfileID: scaleProfile,
				MountID: scaleMount, IdentityHash: scaleIdentity, Entry: entry, Kind: "local_saved", At: recorded,
				Bodies: map[string]model.BlobID{"local": model.BlobID(contentSHA)}},
			Bodies: map[string]Ref{"local": ref}}
		event, err := json.Marshal(version)
		if err != nil {
			return err
		}
		source, err := json.Marshal(ledger{LastRecordedAt: recorded, Schema: 1, Profile: scaleProfile,
			Identity: scaleIdentity, Order: uint64(seq), Sources: map[string]uint64{scaleSource: uint64(seq)}})
		if err != nil {
			return err
		}
		bodyMark, eventMark := 2*seq-1, 2*seq
		fmt.Fprintf(writer, "blob\nmark :%d\n", bodyMark)
		data(content)
		fmt.Fprintf(writer, "blob\nmark :%d\n", eventMark)
		data(event)
		fmt.Fprintf(writer, "commit refs/heads/history\ncommitter DriveBridge <local@drivebridge.invalid> %d +0000\n", recorded.Unix())
		data([]byte("DriveBridge local_saved\n\nEvent-ID: " + id))
		fmt.Fprintf(writer, "M 100644 :%d %s\nM 100644 :%d last-event.json\nM 100644 :%d %s/version.json\n",
			bodyMark, bodyPath, eventMark, eventMark, entryPath)
		_, _ = writer.WriteString("M 100644 inline source-watermarks.json\n")
		data(source)
		_ = writer.WriteByte('\n')
		if seq%1000 == 0 {
			if err := writer.Flush(); err != nil {
				return err
			}
			capacity, err := diskusage.New(r.dir)
			if err != nil {
				return err
			}
			if capacity.Available < 2<<30 {
				return ErrMaintenanceLowSpace
			}
			fmt.Fprintf(os.Stdout, "scale git stream versions=%d logical_bytes=%d free_bytes=%d\n", seq, int64(seq)*scaleBodySize, capacity.Available)
		}
	}
	_, _ = writer.WriteString("done\n")
	return writer.Flush()
}

func TestHistoryMaintenanceScaleCorpus(t *testing.T) {
	root := os.Getenv(scaleRootEnv)
	if root == "" {
		t.Skip("large independent Git fixture is opt-in")
	}
	require.True(t, filepath.IsAbs(root))
	total := scaleVersions
	if size := os.Getenv("DRIVEBRIDGE_HISTORY_SCALE_SMOKE"); size != "" {
		n, err := strconv.Atoi(size)
		require.NoError(t, err)
		require.GreaterOrEqual(t, n, 50)
		require.Less(t, n, scaleVersions)
		total = n
	}
	recent := total / 5
	ctx := context.Background()
	require.NoError(t, platform.EnsurePrivateDir(root))
	require.NoFileExists(t, filepath.Join(root, "scale-corpus.json"))
	require.NoDirExists(t, filepath.Join(root, "history"))
	disk, err := diskusage.New(root)
	require.NoError(t, err)
	require.Greater(t, disk.Available, uint64(total+recent)*scaleBodySize+(2<<30))
	r, err := Open(ctx, scaleOptions(root))
	require.NoError(t, err)
	reader, writer := io.Pipe()
	defer reader.Close()
	cmd := r.gitCommand(ctx, reader, "fast-import", "--quiet", "--done", "--depth=0", "--big-file-threshold=64k", "--max-pack-size=2g")
	cmd.Stderr = os.Stderr
	generated := make(chan error, 1)
	now := time.Now().UTC().Truncate(time.Second)
	go func() {
		err := writeScaleHistory(ctx, r, writer, total, recent, now)
		_ = writer.CloseWithError(err)
		generated <- err
	}()
	err = cmd.Run()
	_ = reader.Close()
	require.NoError(t, err)
	require.NoError(t, <-generated)
	head, err := r.head(ctx)
	require.NoError(t, err)
	require.True(t, validHistoryOID(head))
	count, err := r.git(ctx, nil, "rev-list", "--count", head)
	require.NoError(t, err)
	require.Equal(t, strconv.Itoa(total), strings.TrimSpace(string(count)))
	last, err := r.loadLedger(ctx, head)
	require.NoError(t, err)
	require.Equal(t, uint64(total), last.Sources[scaleSource])
	var packed int64
	packDir := filepath.Join(r.gitDir, "objects", "pack")
	packs, err := os.ReadDir(packDir)
	require.NoError(t, err)
	for _, pack := range packs {
		if strings.HasSuffix(pack.Name(), ".pack") {
			info, err := pack.Info()
			require.NoError(t, err)
			packed += info.Size()
		}
	}
	require.GreaterOrEqual(t, packed, int64(total)*scaleBodySize)
	for _, seq := range []int{1, total / 2, total} {
		commit := head + "~" + strconv.Itoa(total-seq)
		event, err := r.git(ctx, nil, "cat-file", "blob", commit+":last-event.json")
		require.NoError(t, err)
		var v Version
		require.NoError(t, json.Unmarshal(event, &v))
		require.Equal(t, uint64(seq), v.Order)
		stream, err := r.openGitBody(ctx, v.Bodies["local"])
		require.NoError(t, err)
		got, err := io.Copy(io.Discard, stream)
		require.NoError(t, err)
		require.NoError(t, stream.Close())
		require.Equal(t, int64(scaleBodySize), got)
	}
	proof := scaleCorpus{Versions: total, Recent: recent, PayloadBytes: int64(total) * scaleBodySize, PackBytes: packed, Head: head}
	raw, err := json.Marshal(proof)
	require.NoError(t, err)
	require.NoError(t, writePrivate(filepath.Join(root, "scale-corpus.json"), raw))
	fmt.Fprintln(os.Stdout, string(raw))
}
