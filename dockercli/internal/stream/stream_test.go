package stream

import (
	"bytes"
	"strings"
	"testing"
)

func TestDemuxSplitsDockersFrames(t *testing.T) {
	var src bytes.Buffer
	src.Write(Frame(1, []byte("out\n")))
	src.Write(Frame(2, []byte("err\n")))
	src.Write(Frame(1, []byte("more\n")))
	var out, errOut bytes.Buffer
	if err := Demux(&out, &errOut, &src); err != nil {
		t.Fatal(err)
	}
	if out.String() != "out\nmore\n" || errOut.String() != "err\n" {
		t.Fatalf("%q %q", out.String(), errOut.String())
	}
}

func TestDisplayMessagesOnAPipe(t *testing.T) {
	in := strings.NewReader(`{"status":"Pulling from library/busybox","id":"1.36.1"}
{"status":"Downloading","progressDetail":{"current":1,"total":2},"progress":"[=>  ]","id":"abc"}
{"status":"Pull complete","progressDetail":{},"id":"abc"}
{"status":"Digest: sha256:x"}
`)
	var out bytes.Buffer
	if err := DisplayMessages(in, &out, false, 0, nil); err != nil {
		t.Fatal(err)
	}
	want := "1.36.1: Pulling from library/busybox\nabc: Pull complete\nDigest: sha256:x\n"
	if out.String() != want {
		t.Fatalf("%q", out.String())
	}
	err := DisplayMessages(strings.NewReader(`{"errorDetail":{"message":"denied"},"error":"denied"}`+"\n"), &out, false, 0, nil)
	if err == nil || err.Error() != "denied" {
		t.Fatalf("%v", err)
	}
}
