package cmd

import (
	"io/ioutil"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveMemoryCgroupFile(t *testing.T) {
	tests := []struct {
		name string
		info string
		want string
	}{
		{
			name: "v1 container is mount root with hybrid hierarchy",
			info: "13:memory:/kubepods/pod/container\n0::/\n" +
				"10 9 0:1 /kubepods/pod/container /sys/fs/cgroup/memory ro - cgroup cgroup rw,memory\n" +
				"11 9 0:2 / /sys/fs/cgroup/unified ro - cgroup2 cgroup rw\n",
			want: "/sys/fs/cgroup/memory/memory.usage_in_bytes",
		},
		{
			name: "v1 cgroup below mount root",
			info: "5:cpu,memory:/kubepods/pod/container\n" +
				"10 9 0:1 /kubepods/pod /sys/fs/cgroup/memory ro - cgroup cgroup rw,cpu,memory\n",
			want: "/sys/fs/cgroup/memory/container/memory.usage_in_bytes",
		},
		{
			name: "v2 cgroup below mount root",
			info: "0::/parent/container\n" +
				"10 9 0:1 /parent /sys/fs/cgroup ro - cgroup2 cgroup rw\n",
			want: "/sys/fs/cgroup/container/memory.current",
		},
		{
			name: "v2 cgroup namespace root",
			info: "0::/\n10 9 0:1 / /sys/fs/cgroup ro - cgroup2 cgroup rw\n",
			want: "/sys/fs/cgroup/memory.current",
		},
		{
			name: "escaped mount path",
			info: "0::/parent/container\n" +
				"10 9 0:1 /parent /sys/fs/cgroup/a\\040b ro - cgroup2 cgroup rw\n",
			want: "/sys/fs/cgroup/a b/container/memory.current",
		},
		{
			name: "most specific mount",
			info: "5:memory:/parent/container\n" +
				"10 9 0:1 / /sys/fs/cgroup/all ro - cgroup cgroup rw,memory\n" +
				"11 9 0:1 /parent /sys/fs/cgroup/parent ro - cgroup cgroup rw,memory\n",
			want: "/sys/fs/cgroup/parent/container/memory.usage_in_bytes",
		},
		{
			name: "unrelated root must not match prefix",
			info: "5:memory:/pod-other/container\n" +
				"10 9 0:1 /pod /sys/fs/cgroup/memory ro - cgroup cgroup rw,memory\n",
		},
		{
			name: "missing memory controller",
			info: "5:cpu:/container\n10 9 0:1 / /sys/fs/cgroup/cpu ro - cgroup cgroup rw,cpu\n",
		},
		{
			name: "invalid mount escape",
			info: "0::/\n10 9 0:1 / /sys/fs/cgroup/invalid\\08x ro - cgroup2 cgroup rw\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveMemoryCgroupFile(tt.info)
			if tt.want == "" {
				if err == nil {
					t.Fatalf("resolveMemoryCgroupFile() = %q, want an error", got)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("resolveMemoryCgroupFile() = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestParseWatchedPod(t *testing.T) {
	pod, ok := parseWatchedPod("app 1/1 Running 3 (15h ago) 3d1h")
	if !ok || pod.name != "app" || pod.status != "Running" || pod.age != "3d1h" {
		t.Fatalf("parseWatchedPod() = %+v, %t", pod, ok)
	}
	if _, ok := parseWatchedPod("invalid row"); ok {
		t.Fatal("short status row should not be accepted")
	}
}

func TestWatchMemoryRunningPodsAndPartialFailure(t *testing.T) {
	tmp := t.TempDir()
	logFile := filepath.Join(tmp, "kubectl.log")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$JJ_FAKE_KUBECTL_LOG"
if [ "$1" = get ]; then
  case "$3" in
    live)
      printf '%s\n' '{"status":{"phase":"Running","containerStatuses":[{"name":"app","state":{"running":{}}},{"name":"waiting","state":{"waiting":{}}}],"initContainerStatuses":[{"name":"sidecar","state":{"running":{}}},{"name":"completed-init","state":{"terminated":{}}}],"ephemeralContainerStatuses":[{"name":"debug","state":{"running":{}}}]}}'
      ;;
    partial)
      printf '%s\n' '{"status":{"phase":"Running","containerStatuses":[{"name":"app","state":{"running":{}}},{"name":"broken","state":{"running":{}}}]}}'
      ;;
    stale)
      printf '%s\n' '{"status":{"phase":"Pending"}}'
      ;;
    *) exit 1 ;;
  esac
  exit 0
fi
if [ "$1" = exec ]; then
  if [ "$6" = broken ]; then exit 1; fi
  if [ "${9}" = /proc/self/cgroup ]; then
    if [ "$6" = sidecar ]; then
      printf '%s\n' '0::/container' '10 9 0:1 /container /sys/fs/cgroup ro - cgroup2 cgroup rw'
    else
      printf '%s\n' '5:memory:/pod/container' '10 9 0:1 /pod/container /sys/fs/cgroup/memory ro - cgroup cgroup rw,memory'
    fi
    exit 0
  fi
  case "$6:${9}" in
    app:/sys/fs/cgroup/memory/memory.usage_in_bytes) echo 10485760 ;;
    sidecar:/sys/fs/cgroup/memory.current) echo 20971520 ;;
    debug:/sys/fs/cgroup/memory/memory.usage_in_bytes) echo 5242880 ;;
    *) exit 1 ;;
  esac
  exit 0
fi
exit 1
`
	if err := ioutil.WriteFile(filepath.Join(tmp, "kubectl"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	oldPath, oldLog := os.Getenv("PATH"), os.Getenv("JJ_FAKE_KUBECTL_LOG")
	if err := os.Setenv("PATH", tmp+string(os.PathListSeparator)+oldPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Setenv("JJ_FAKE_KUBECTL_LOG", logFile); err != nil {
		t.Fatal(err)
	}
	defer os.Setenv("PATH", oldPath)
	defer os.Setenv("JJ_FAKE_KUBECTL_LOG", oldLog)

	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStdout := os.Stdout
	os.Stdout = write
	printWatchedPods([]watchedPod{
		{name: "live", ready: "1/1", status: "Running", age: "1h"},
		{name: "pending", ready: "0/1", status: "Pending", age: "1m"},
		{name: "crashed", ready: "0/1", status: "CrashLoopBackOff", age: "2m"},
		{name: "partial", ready: "1/2", status: "Running", age: "3m"},
		{name: "stale", ready: "1/1", status: "Running", age: "4m"},
	}, "test-ns")
	write.Close()
	os.Stdout = oldStdout
	output, err := ioutil.ReadAll(read)
	read.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"live: Running (1/1, Age: 1h, Memory: 35.0 MiB)",
		"pending: Pending (0/1, Age: 1m)",
		"crashed: CrashLoopBackOff (0/1, Age: 2m)",
		"partial: Running (1/2, Age: 3m, Memory: N/A (1/2 容器可采集)) - 未完全就绪",
		"stale: Running (1/1, Age: 4m, Memory: N/A)",
	} {
		if !strings.Contains(string(output), want) {
			t.Errorf("output missing %q:\n%s", want, output)
		}
	}
	calls, err := ioutil.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"pending", "crashed", "waiting", "completed-init", "exec stale"} {
		if strings.Contains(string(calls), forbidden) {
			t.Errorf("unexpected kubectl call containing %q:\n%s", forbidden, calls)
		}
	}
	for _, expected := range []string{
		"get pod live -n test-ns -o json",
		"exec live -n test-ns -c app -- cat /sys/fs/cgroup/memory/memory.usage_in_bytes",
		"exec live -n test-ns -c sidecar -- cat /sys/fs/cgroup/memory.current",
		"exec live -n test-ns -c debug -- cat /sys/fs/cgroup/memory/memory.usage_in_bytes",
	} {
		if !strings.Contains(string(calls), expected) {
			t.Errorf("kubectl calls missing %q:\n%s", expected, calls)
		}
	}
}
