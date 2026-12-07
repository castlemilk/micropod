package opts

import (
	"encoding/json"
	"os"
	"path/filepath"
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

// Ranges as go-connections nat.ParsePortSpec (docker's parser) reads them:
// ranges of one size map one to one; a host range with one container port
// is where the engine picks a host port; any other pair of sizes is
// refused, a single host port for a container range included (it would
// bind both container ports to the one host port).
func TestPortRangesAsDockerReadsThem(t *testing.T) {
	for _, tc := range []struct {
		spec string
		want map[string][]PortBinding
		err  string
	}{
		{spec: "9000-9001:8000-8001", want: map[string][]PortBinding{
			"8000/tcp": {{HostPort: "9000"}}, "8001/tcp": {{HostPort: "9001"}}}},
		{spec: "8080-8081:80", want: map[string][]PortBinding{"80/tcp": {{HostPort: "8080-8081"}}}},
		{spec: "127.0.0.1::80-81/udp", want: map[string][]PortBinding{
			"80/udp": {{HostIP: "127.0.0.1"}}, "81/udp": {{HostIP: "127.0.0.1"}}}},
		{spec: "8080:80-81", err: "invalid ranges specified for container and host Ports: 80-81 and 8080"},
		{spec: "8080-8082:80-81", err: "invalid ranges specified for container and host Ports: 80-81 and 8080-8082"},
	} {
		_, bindings, err := Ports([]string{tc.spec})
		if tc.err != "" {
			if err == nil || err.Error() != tc.err {
				t.Errorf("%s: %v %v, want %q", tc.spec, bindings, err, tc.err)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(bindings, tc.want) {
			t.Errorf("%s: %+v %v, want %+v", tc.spec, bindings, err, tc.want)
		}
	}
}

// A file saved as "UTF-8 with BOM" keeps its first variable: docker drops
// the mark from the first line.
func TestEnvFileDropsAByteOrderMark(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("\xEF\xBB\xBFFIRST=1\n# c\n  SECOND=two words \nFROM_ENV\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := EnvFile(path, func(k string) (string, bool) { return "env", k == "FROM_ENV" })
	if want := []string{"FIRST=1", "SECOND=two words ", "FROM_ENV=env"}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%q %v, want %q", got, err, want)
	}
}

// --mount takes docker 29's keys and sends them as docker does; docker's
// own refusals are docker's words.
func TestParseMountTakesDockersKeys(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		spec string
		want string // the mount as sent
		err  string
	}{
		{spec: "type=volume,src=v,dst=/d,volume-label=a=b,volume-label=c,volume-opt=o=1,volume-driver=local,volume-subpath=sub,volume-nocopy",
			want: `{"Type":"volume","Source":"v","Target":"/d","VolumeOptions":{"DriverConfig":{"Name":"local","Options":{"o":"1"}},"Labels":{"a":"b","c":""},"NoCopy":true,"Subpath":"sub"}}`},
		{spec: "type=bind,source=./rel,target=/r,bind-create-src,bind-propagation=RSlave",
			want: `{"Type":"bind","Source":"` + filepath.Join(wd, "rel") + `","Target":"/r","BindOptions":{"CreateMountpoint":true,"Propagation":"rslave"}}`},
		{spec: "type=bind,src=/h,dst=/c,bind-recursive=disabled",
			want: `{"Type":"bind","Source":"/h","Target":"/c","BindOptions":{"NonRecursive":true}}`},
		{spec: "type=bind,src=/h,dst=/c,bind-recursive=enabled", want: `{"Type":"bind","Source":"/h","Target":"/c"}`},
		{spec: "type=bind,src=/h,dst=/c,readonly,bind-recursive=writable",
			want: `{"Type":"bind","Source":"/h","Target":"/c","ReadOnly":true,"BindOptions":{"ReadOnlyNonRecursive":true}}`},
		{spec: "type=bind,src=/h,dst=/c,ro=true,bind-recursive=readonly,bind-propagation=rprivate",
			want: `{"Type":"bind","Source":"/h","Target":"/c","ReadOnly":true,"BindOptions":{"Propagation":"rprivate","ReadOnlyForceRecursive":true}}`},
		{spec: "type=Image,src=alpine,dst=/i,image-subpath=etc",
			want: `{"Type":"image","Source":"alpine","Target":"/i","ImageOptions":{"Subpath":"etc"}}`},
		{spec: "type=tmpfs,dst=/t,tmpfs-size=1m,tmpfs-mode=1770",
			want: `{"Type":"tmpfs","Target":"/t","TmpfsOptions":{"Mode":1016,"SizeBytes":1048576}}`},
		{spec: "type=bind,src=/h,dst=/c,bind-nonrecursive", err: "bind-nonrecursive is deprecated, use bind-recursive=disabled instead"},
		{spec: "type=bind,src=/h,dst=/c,bind-recursive=sometimes",
			err: `invalid value for bind-recursive: sometimes (must be "enabled", "disabled", "writable", or "readonly")`},
		{spec: "type=bind,src=/h,dst=/c,bind-recursive=writable",
			err: "option 'bind-recursive=writable' requires 'readonly' to be specified in conjunction"},
		{spec: "type=bind,src=/h,dst=/c,readonly,bind-recursive=readonly",
			err: "option 'bind-recursive=readonly' requires 'bind-propagation=rprivate' to be specified in conjunction"},
		{spec: "type=volume,src=v,dst=/d,bind-propagation=rshared", err: "cannot mix 'bind-*' options with mount type 'volume'"},
		{spec: "type=bind,src=/h,dst=/d,volume-label=a=b", err: "cannot mix 'volume-*' options with mount type 'bind'"},
		{spec: "type=volume,dst=/d,image-subpath=x", err: "cannot mix 'image-*' options with mount type 'volume'"},
		{spec: "type=volume,dst=/d,tmpfs-size=1m", err: "cannot mix 'tmpfs-*' options with mount type 'volume'"},
		{spec: "type=volume,dst=/d,volume-subpath", err: "invalid field 'volume-subpath' must be a key=value pair"},
		{spec: "type=volume,dst=/d,bogus=1", err: "unexpected key 'bogus' in 'bogus=1'"},
	} {
		m, err := ParseMount(tc.spec)
		if tc.err != "" {
			if err == nil || err.Error() != tc.err {
				t.Errorf("%s: %+v %v, want %q", tc.spec, m, err, tc.err)
			}
			continue
		}
		got, _ := json.Marshal(m)
		if err != nil || string(got) != tc.want {
			t.Errorf("%s:\n got %s %v\nwant %s", tc.spec, got, err, tc.want)
		}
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
