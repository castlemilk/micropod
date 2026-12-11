package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"testing"
)

type countingWriter struct {
	bytes.Buffer
	writes int
}

func (c *countingWriter) Write(p []byte) (int, error) {
	c.writes++
	return c.Buffer.Write(p)
}

func TestExecFramingRoundtrip(t *testing.T) {
	var buf bytes.Buffer
	req := ExecRequest{
		Argv:           []string{"/bin/sh", "-c", "echo hi"},
		Env:            []string{"FOO=bar"},
		Workdir:        "/tmp",
		TTY:            true,
		Cols:           120,
		Rows:           40,
		PoweroffOnExit: true,
	}
	rawReq, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeExecFrame(&buf, frameExecReq, rawReq); err != nil {
		t.Fatal(err)
	}
	var resize [4]byte
	binary.BigEndian.PutUint16(resize[0:2], 132)
	binary.BigEndian.PutUint16(resize[2:4], 43)
	if err := writeExecFrame(&buf, frameResize, resize[:]); err != nil {
		t.Fatal(err)
	}
	exitBytes := encodeExitPayload(42)
	if err := writeExecFrame(&buf, frameExit, exitBytes[:]); err != nil {
		t.Fatal(err)
	}

	typ, payload, err := readExecFrame(&buf)
	if err != nil || typ != frameExecReq {
		t.Fatalf("frame 1: (%x, %v)", typ, err)
	}
	gotReq, err := decodeExecRequest(payload)
	if err != nil || len(gotReq.Argv) != 3 || gotReq.Cols != 120 || !gotReq.PoweroffOnExit {
		t.Fatalf("decoded req: %+v err=%v", gotReq, err)
	}

	typ, payload, err = readExecFrame(&buf)
	if err != nil || typ != frameResize {
		t.Fatalf("frame 2: (%x, %v)", typ, err)
	}
	cols, rows, ok := decodeResizePayload(payload)
	if !ok || cols != 132 || rows != 43 {
		t.Fatalf("resize: (%d, %d, %v)", cols, rows, ok)
	}

	typ, payload, err = readExecFrame(&buf)
	if err != nil || typ != frameExit {
		t.Fatalf("frame 3: (%x, %v)", typ, err)
	}
	if code := int32(binary.BigEndian.Uint32(payload)); code != 42 {
		t.Fatalf("exit code: %d, want 42", code)
	}
}

func TestWriteExecFrameCoalescesSingleWrite(t *testing.T) {
	for _, size := range []int{0, 12, 507, 508, 4096, 64 * 1024, 64*1024 + 100} {
		var cw countingWriter
		payload := bytes.Repeat([]byte("a"), size)
		if err := writeExecFrame(&cw, frameStdout, payload); err != nil {
			t.Fatalf("size=%d: writeExecFrame: %v", size, err)
		}
		if cw.writes != 1 {
			t.Fatalf("size=%d: got %d Write calls, want 1", size, cw.writes)
		}
		typ, got, err := readExecFrame(&cw.Buffer)
		if err != nil || typ != frameStdout || !bytes.Equal(got, payload) {
			t.Fatalf("size=%d: roundtrip mismatch typ=%x len=%d err=%v", size, typ, len(got), err)
		}
	}
}

func TestPingPongAndInlineVMSpec(t *testing.T) {
	var buf bytes.Buffer
	if err := writeExecFrame(&buf, framePing, nil); err != nil {
		t.Fatal(err)
	}
	if err := writeExecFrame(&buf, framePong, nil); err != nil {
		t.Fatal(err)
	}
	if typ, payload, err := readExecFrame(&buf); err != nil || typ != framePing || len(payload) != 0 {
		t.Fatalf("ping: typ=%x len=%d err=%v", typ, len(payload), err)
	}
	if typ, payload, err := readExecFrame(&buf); err != nil || typ != framePong || len(payload) != 0 {
		t.Fatalf("pong: typ=%x len=%d err=%v", typ, len(payload), err)
	}

	want := VMSpec{
		Hostname:     "sbx-fast",
		Network:      true,
		DNS:          []string{"1.1.1.1"},
		TmpfsTmp:     true,
		TmpSizeMiB:   512,
		FastPoweroff: true,
		Shares:       []VMShareSpec{{Tag: "sbx-0", Target: "/work", ReadOnly: true}},
	}
	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	var got VMSpec
	if err := decodeInlineVMSpec(encoded, &got); err != nil {
		t.Fatalf("decodeInlineVMSpec: %v", err)
	}
	if got.Hostname != want.Hostname || !got.Network || !got.FastPoweroff || len(got.Shares) != 1 || got.Shares[0].Target != "/work" {
		t.Fatalf("decoded spec mismatch: got=%+v want=%+v", got, want)
	}
}
