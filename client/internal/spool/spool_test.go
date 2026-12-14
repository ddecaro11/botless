package spool

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"botless/client/internal/audio"
	"botless/client/internal/chunker"
	"botless/client/internal/keystore"
)

func TestChunkRoundTripIsEncrypted(t *testing.T) {
	dir := t.TempDir()
	store := &keystore.Memory{}
	s, err := Open(dir, store)
	if err != nil {
		t.Fatal(err)
	}
	m := Meeting{ClientID: "m1", Title: "t", StartedAt: time.Now(), State: StateRecording}
	if err := s.SaveMeeting(m); err != nil {
		t.Fatal(err)
	}
	wav := chunker.EncodeWAV([]int16{1, 2, 3, 0x4142}, 16000)
	in := chunker.Chunk{Track: audio.TrackSystem, Seq: 3, StartMs: 90000, DurationMs: 30000, WAV: wav}
	if err := s.PutChunk("m1", in); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "m1", "chunks", "system-000003.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("RIFF")) || bytes.Contains(raw, []byte("start_ms")) {
		t.Fatal("chunk stored in clear text")
	}

	// A fresh Spool with the same key store reads it back.
	s2, err := Open(dir, store)
	if err != nil {
		t.Fatal(err)
	}
	refs, err := s2.PendingChunks("m1")
	if err != nil || len(refs) != 1 {
		t.Fatalf("refs %v err %v", refs, err)
	}
	out, err := s2.ReadChunk(refs[0])
	if err != nil {
		t.Fatal(err)
	}
	if out.Seq != 3 || out.StartMs != 90000 || out.DurationMs != 30000 || !bytes.Equal(out.WAV, wav) {
		t.Fatalf("round trip mismatch: %+v", out)
	}

	// A different key cannot read it.
	s3, _ := Open(dir, &keystore.Memory{})
	if _, err := s3.ReadChunk(refs[0]); err == nil {
		t.Fatal("read with the wrong key succeeded")
	}
}

func TestPendingOrderAndUpdate(t *testing.T) {
	s, _ := Open(t.TempDir(), &keystore.Memory{})
	_ = s.SaveMeeting(Meeting{ClientID: "m", StartedAt: time.Now(), State: StateRecording})
	for _, c := range []chunker.Chunk{
		{Track: audio.TrackSystem, Seq: 1}, {Track: audio.TrackMic, Seq: 1},
		{Track: audio.TrackSystem, Seq: 0}, {Track: audio.TrackMic, Seq: 10},
	} {
		c.WAV = chunker.EncodeWAV(nil, 16000)
		_ = s.PutChunk("m", c)
	}
	refs, _ := s.PendingChunks("m")
	got := ""
	for _, r := range refs {
		got += string(r.Track) + ":" + string(rune('0'+r.Seq%10)) + " "
	}
	if got != "system:0 mic:1 system:1 mic:0 " { // seq 10 sorts last
		t.Fatalf("order %q", got)
	}
	m, err := s.Update("m", func(m *Meeting) error { m.ServerID = "srv"; return nil })
	if err != nil || m.ServerID != "srv" {
		t.Fatal("update failed")
	}
	if again, _ := s.Meeting("m"); again.ServerID != "srv" {
		t.Fatal("update not persisted")
	}
}
