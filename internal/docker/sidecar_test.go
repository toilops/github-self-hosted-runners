package docker

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSidecarArgs(t *testing.T) {
	args := SidecarSpec{Name: "s", Image: "sha256:abc", Network: "container:n", CPUs: "2", Memory: "4g", PidsLimit: 64,
		Labels: map[string]string{LabelRole: "docker", LabelOwner: "me"}, MaxDuration: time.Hour}.Args("/tmp/p.json")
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
	if n := strings.Count(joined, "volume-label=dev.ghsr.owner=me"); n != 3 {
		t.Errorf("%d labelled volumes in %s", n, joined)
	}
	if !strings.Contains(joined, "GHSR_MAX_SECONDS=3900") {
		t.Errorf("no deadline in %s", joined)
	}
}

func TestSidecarSeccomp(t *testing.T) {
	b, err := sidecarSeccomp()
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Syscalls []struct {
			Names []string
			Args  []struct {
				Value int
				Op    string
			}
		}
	}
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	denied := map[int]bool{}
	above, names := -1, map[string]bool{}
	for _, s := range p.Syscalls {
		for _, n := range s.Names {
			names[n] = true
		}
		if s.Names[0] == "socket" {
			if a := s.Args[0]; a.Op == "SCMP_CMP_GT" {
				above = a.Value
			} else {
				denied[a.Value] = true
			}
		}
	}
	for f := range 64 {
		allowed := slices.Contains([]int{1, 2, 10, 16, 17}, f)
		if got := !denied[f] && (above < 0 || f <= above); got != allowed {
			t.Errorf("address family %d allowed = %v", f, got)
		}
	}
	if !names["socketcall"] || !names["bpf"] {
		t.Errorf("denied %v", names)
	}
}

const mounts = `[{"Type":"volume","Name":"w","Destination":"/home/runner/_work"},{"Type":"volume","Name":"s","Destination":"/home/runner/.ghsr-docker"},{"Type":"volume","Name":"d","Destination":"/home/runner/.local/share/docker"}]`

func TestStartSidecar(t *testing.T) {
	d := fakeDocker(t, `case "$*" in
info*) echo '{}' ;;
*Mounts*) echo '`+mounts+`' ;;
*df*) echo Avail; echo 6000000000 ;;
wait*) echo 137 ;;
*OOMKilled*) echo ' (out of memory)' ;;
logs*) echo last words >&2 ;;
esac`)
	sc, err := d.StartSidecar(context.Background(), SidecarSpec{Name: "s1", Image: "i"})
	if err != nil {
		t.Fatal(err)
	}
	// The job gets the workspace and the socket, not the daemon's data.
	if len(sc.Volumes) != 2 || sc.Volumes["w"] != "/home/runner/_work" || sc.Volumes["s"] != "/home/runner/.ghsr-docker" {
		t.Errorf("volumes %v", sc.Volumes)
	}
	if err := sc.Wait(context.Background()); err == nil || err.Error() != "exited with status 137 (out of memory): last words" {
		t.Errorf("Wait: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sc.Wait(ctx); err != nil {
		t.Errorf("Wait after the job: %v", err)
	}
	if err := sc.Remove(); err != nil {
		t.Error(err)
	}
	if log := calls(t, d); !strings.Contains(log, "volume rm --force w s d") {
		t.Errorf("calls:\n%s", log)
	}
}

func TestStartSidecarFailureCleansUp(t *testing.T) {
	d := fakeDocker(t, `case "$*" in
info*) echo '{}' ;;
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

func TestStartSidecarRefusals(t *testing.T) {
	for name, tc := range map[string]struct{ info, free, want string }{
		"disk full": {"{}", "1000000000", "only 0.9 GB free"},
		"rootless":  {`{"SecurityOptions":["name=seccomp,profile=builtin","name=rootless"]}`, "6000000000", "rootless or uses userns-remap"},
		"remap":     {`{"SecurityOptions":["name=userns"]}`, "6000000000", "rootless or uses userns-remap"},
	} {
		t.Run(name, func(t *testing.T) {
			d := fakeDocker(t, `case "$*" in
info*) echo '`+tc.info+`' ;;
*Mounts*) echo '`+mounts+`' ;;
*df*) echo Avail; echo `+tc.free+` ;;
esac`)
			if _, err := d.StartSidecar(context.Background(), SidecarSpec{Name: "s1", Image: "i"}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestRemoveVolumes(t *testing.T) {
	d := fakeDocker(t, `case "$*" in "volume ls"*) echo v1; echo v2 ;; esac`)
	if err := d.RemoveVolumes(context.Background(), "me"); err != nil {
		t.Fatal(err)
	}
	if log := calls(t, d); !strings.Contains(log, "label=dev.ghsr.owner=me") || !strings.Contains(log, "volume rm --force v1 v2") {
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
