package opts

import (
	"reflect"
	"testing"
)

func TestPortsAsDockerReadsThem(t *testing.T) {
	exposed, bindings, err := Ports([]string{"8080:80", "127.0.0.1::53/udp", "9000-9001:9000-9001"})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"80/tcp", "53/udp", "9000/tcp", "9001/tcp"} {
		if _, ok := exposed[p]; !ok {
			t.Errorf("%s not exposed: %v", p, exposed)
		}
	}
	if got := bindings["80/tcp"]; !reflect.DeepEqual(got, []PortBinding{{HostPort: "8080"}}) {
		t.Errorf("80/tcp: %+v", got)
	}
	if got := bindings["53/udp"]; !reflect.DeepEqual(got, []PortBinding{{HostIP: "127.0.0.1"}}) {
		t.Errorf("53/udp: %+v", got)
	}
	if _, _, err := Ports([]string{"nope"}); err == nil {
		t.Error("a bad port spec is an error")
	}
}

func TestFiltersAreDockersFlag(t *testing.T) {
	v := NewFilterValue()
	if err := v.Set("Label=a=b"); err != nil {
		t.Fatal(err)
	}
	if err := v.Set("bogus"); err == nil || err.Error() != "bad format of filter (expected name=value)" {
		t.Fatalf("%v", err)
	}
	f, _ := v.Parsed()
	if f.Encode() != `{"label":{"a=b":true}}` || v.Type() != "filter" {
		t.Fatalf("%s %s", f.Encode(), v.Type())
	}
}

func TestSizesAndCPUs(t *testing.T) {
	var mem, swap, cpus int64
	if err := (MemBytes{V: &mem}).Set("64m"); err != nil || mem != 64<<20 {
		t.Fatalf("%d %v", mem, err)
	}
	if err := (MemBytes{V: &mem}).Set("abc"); err == nil || err.Error() != "invalid size: 'abc'" {
		t.Fatalf("%v", err)
	}
	if err := (MemSwapBytes{MemBytes{V: &swap}}).Set("-1"); err != nil || swap != -1 {
		t.Fatalf("%d %v", swap, err)
	}
	if err := (CPUs{V: &cpus}).Set("1.5"); err != nil || cpus != 1_500_000_000 {
		t.Fatalf("%d %v", cpus, err)
	}
	if err := (CPUs{V: &cpus}).Set("0.0000000001"); err == nil || err.Error() != "value is too precise" {
		t.Fatalf("%v", err)
	}
}
