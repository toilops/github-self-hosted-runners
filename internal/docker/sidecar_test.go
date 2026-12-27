package docker

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestSidecarArgs(t *testing.T) {
	args := SidecarSpec{Name: "s", Image: "sha256:abc", Network: "container:n", CPUs: "2", Memory: "4g", PidsLimit: 64,
		Labels: map[string]string{LabelRole: "docker"}}.Args("/tmp/p.json")
	joined := strings.Join(args, " ")
	for _, want := range []string{"--pull=never", "--network container:n", "--cap-drop ALL --cap-add SETUID --cap-add SETGID",
		"seccomp=/tmp/p.json", "--memory 4g --memory-swap 4g", "--pids-limit 64"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %s", want, joined)
		}
	}
	if slices.Contains(args, "--privileged") || strings.Contains(joined, "/var/run/docker.sock") || strings.Contains(joined, "seccomp=unconfined") {
		t.Errorf("too much in %s", joined)
	}
	if n := strings.Count(joined, "--cap-add"); n != 2 {
		t.Errorf("%d capabilities added", n)
	}
	if args[len(args)-1] != "sha256:abc" {
		t.Errorf("image must be last: %v", args)
	}
	if !json.Valid(sidecarSeccomp) {
		t.Error("seccomp profile is not JSON")
	}
}

const mounts = `[{"Type":"volume","Name":"w","Destination":"/home/runner/_work"},{"Type":"volume","Name":"s","Destination":"/home/runner/.ghsr-docker"},{"Type":"volume","Name":"d","Destination":"/home/runner/.local/share/docker"}]`

func TestStartSidecar(t *testing.T) {
	d := fakeDocker(t, `case "$*" in *Mounts*) echo '`+mounts+`' ;; esac`)
	sc, err := d.StartSidecar(context.Background(), SidecarSpec{Name: "s1", Image: "i"})
	if err != nil {
		t.Fatal(err)
	}
	// The job gets the workspace and the socket, not the daemon's data.
	if len(sc.Volumes) != 2 || sc.Volumes["w"] != "/home/runner/_work" || sc.Volumes["s"] != "/home/runner/.ghsr-docker" {
		t.Errorf("volumes %v", sc.Volumes)
	}
	sc.Remove()
	if log := calls(t, d); !strings.Contains(log, "volume rm --force w s d") {
		t.Errorf("calls:\n%s", log)
	}
}

func TestStartSidecarFailureCleansUp(t *testing.T) {
	d := fakeDocker(t, `case "$*" in
*Mounts*) echo '`+mounts+`' ;;
*State.Running*) echo false ;;
exec*) exit 1 ;;
logs*) echo "newuidmap failed" >&2 ;;
esac`)
	_, err := d.StartSidecar(context.Background(), SidecarSpec{Name: "s1", Image: "i"})
	if err == nil || !strings.Contains(err.Error(), "newuidmap failed") {
		t.Fatalf("err = %v", err)
	}
	log := calls(t, d)
	if i, j := strings.Index(log, "logs --tail"), strings.LastIndex(log, "rm --force --volumes s1"); i < 0 || j < i || !strings.Contains(log, "volume rm --force w s d") {
		t.Errorf("calls:\n%s", log)
	}
}

func TestListManagedJobsFirst(t *testing.T) {
	d := fakeDocker(t, `case "$1" in ps) echo a b ;; inspect)
echo '{"Name":"/x-docker","Config":{"Labels":{"dev.ghsr.role":"docker"}}}'
echo '{"Name":"/x","Config":{"Labels":{"dev.ghsr.role":"job"}}}' ;; esac`)
	cs, err := d.ListManaged(context.Background())
	if err != nil || len(cs) != 2 || cs[0].Name != "x" {
		t.Errorf("%+v %v", cs, err)
	}
}
