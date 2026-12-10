package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"testing"
)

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
