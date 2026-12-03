package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	watchMemoryTimeout     = 5 * time.Second
	watchMemoryConcurrency = 4
)

type watchedPod struct {
	name   string
	ready  string
	status string
	age    string
}

type memoryContainerStatus struct {
	Name  string `json:"name"`
	State struct {
		Running *struct{} `json:"running"`
	} `json:"state"`
}

type podMemoryInfo struct {
	Status struct {
		Phase                      string                  `json:"phase"`
		ContainerStatuses          []memoryContainerStatus `json:"containerStatuses"`
		InitContainerStatuses      []memoryContainerStatus `json:"initContainerStatuses"`
		EphemeralContainerStatuses []memoryContainerStatus `json:"ephemeralContainerStatuses"`
	} `json:"status"`
}

func parseWatchedPod(line string) (watchedPod, bool) {
	fields := strings.Fields(line)
	if len(fields) < 3 {
		return watchedPod{}, false
	}
	pod := watchedPod{name: fields[0], ready: fields[1], status: fields[2]}
	if len(fields) >= 5 {
		// kubectl can include a parenthesized last-restart time in RESTARTS.
		pod.age = fields[len(fields)-1]
	}
	return pod, true
}

// printWatchedPods preserves the status output when memory collection fails.
// Only Pods whose displayed status is Running enter the collection path.
func printWatchedPods(pods []watchedPod, namespace string) {
	memory := make([]string, len(pods))
	ctx, cancel := context.WithTimeout(context.Background(), watchMemoryTimeout)
	defer cancel()
	semaphore := make(chan struct{}, watchMemoryConcurrency)
	var wg sync.WaitGroup

	for i, pod := range pods {
		if pod.status != "Running" {
			continue
		}
		wg.Add(1)
		go func(i int, podName string) {
			defer wg.Done()
			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
				memory[i] = readPodMemory(ctx, podName, namespace)
			case <-ctx.Done():
				memory[i] = "N/A"
			}
		}(i, pod.name)
	}
	wg.Wait()

	for i, pod := range pods {
		details := fmt.Sprintf("%s (%s, Age: %s", pod.status, pod.ready, pod.age)
		if pod.status == "Running" {
			details += ", Memory: " + memory[i]
		}
		details += ")"
		if pod.status == "Running" && strings.Contains(pod.ready, "/") {
			readyParts := strings.Split(pod.ready, "/")
			if len(readyParts) == 2 && readyParts[0] == readyParts[1] {
				fmt.Printf("✅ %s: %s\n", pod.name, details)
			} else {
				fmt.Printf("⚠️  %s: %s - 未完全就绪\n", pod.name, details)
			}
		} else {
			fmt.Printf("❌ %s: %s\n", pod.name, details)
		}
	}
}

func readPodMemory(ctx context.Context, podName, namespace string) string {
	output, err := exec.CommandContext(ctx, "kubectl", "get", "pod", podName, "-n", namespace, "-o", "json").Output()
	if err != nil {
		return "N/A"
	}
	var pod podMemoryInfo
	if err := json.Unmarshal(output, &pod); err != nil || pod.Status.Phase != "Running" {
		return "N/A"
	}

	var containers []string
	for _, statuses := range [][]memoryContainerStatus{
		pod.Status.ContainerStatuses,
		pod.Status.InitContainerStatuses,
		pod.Status.EphemeralContainerStatuses,
	} {
		for _, container := range statuses {
			if container.Name != "" && container.State.Running != nil {
				containers = append(containers, container.Name)
			}
		}
	}
	if len(containers) == 0 {
		return "N/A"
	}

	var total uint64
	collected := 0
	for _, container := range containers {
		usage, err := readContainerMemory(ctx, podName, namespace, container)
		if err != nil || usage > ^uint64(0)-total {
			continue
		}
		total += usage
		collected++
	}
	if collected != len(containers) {
		return fmt.Sprintf("N/A (%d/%d 容器可采集)", collected, len(containers))
	}
	return fmt.Sprintf("%.1f MiB", float64(total)/(1024*1024))
}

func readContainerMemory(ctx context.Context, podName, namespace, container string) (uint64, error) {
	args := []string{"exec", podName, "-n", namespace, "-c", container, "--", "cat"}
	infoArgs := append(append([]string(nil), args...), "/proc/self/cgroup", "/proc/self/mountinfo")
	info, err := exec.CommandContext(ctx, "kubectl", infoArgs...).Output()
	if err != nil {
		return 0, err
	}
	memoryFile, err := resolveMemoryCgroupFile(string(info))
	if err != nil {
		return 0, err
	}
	usageArgs := append(append([]string(nil), args...), memoryFile)
	usage, err := exec.CommandContext(ctx, "kubectl", usageArgs...).Output()
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(usage)), 10, 64)
}

// resolveMemoryCgroupFile maps the process cgroup through its actual mount root;
// reading the mount point alone could instead report a parent or host cgroup.
func resolveMemoryCgroupFile(info string) (string, error) {
	var v1Path, v2Path string
	lines := strings.Split(info, "\n")
	for _, line := range lines {
		if strings.Contains(line, " - ") {
			continue
		}
		fields := strings.SplitN(line, ":", 3)
		if len(fields) != 3 {
			continue
		}
		if _, err := strconv.Atoi(fields[0]); err != nil {
			continue
		}
		if hasCommaField(fields[1], "memory") {
			v1Path = fields[2]
		} else if fields[0] == "0" && fields[1] == "" {
			v2Path = fields[2]
		}
	}

	bestRootLen := -1
	bestFile := ""
	for _, line := range lines {
		parts := strings.SplitN(line, " - ", 2)
		if len(parts) != 2 {
			continue
		}
		before, after := strings.Fields(parts[0]), strings.Fields(parts[1])
		if len(before) < 6 || len(after) < 3 {
			continue
		}
		var cgroupPath, filename string
		switch {
		case v1Path != "" && after[0] == "cgroup" && hasCommaField(after[2], "memory"):
			cgroupPath, filename = v1Path, "memory.usage_in_bytes"
		case v1Path == "" && v2Path != "" && after[0] == "cgroup2":
			cgroupPath, filename = v2Path, "memory.current"
		default:
			continue
		}
		root, err := unescapeMountField(before[3])
		if err != nil {
			continue
		}
		mountpoint, err := unescapeMountField(before[4])
		if err != nil || !path.IsAbs(mountpoint) {
			continue
		}
		relative, ok := relativeCgroupPath(cgroupPath, root)
		if !ok || len(path.Clean(root)) <= bestRootLen {
			continue
		}
		bestRootLen = len(path.Clean(root))
		bestFile = path.Join(mountpoint, relative, filename)
	}
	if bestFile == "" {
		return "", fmt.Errorf("memory cgroup mount not found")
	}
	return bestFile, nil
}

func hasCommaField(list, value string) bool {
	for _, field := range strings.Split(list, ",") {
		if field == value {
			return true
		}
	}
	return false
}

func relativeCgroupPath(cgroupPath, root string) (string, bool) {
	if !path.IsAbs(cgroupPath) || !path.IsAbs(root) {
		return "", false
	}
	cgroupPath, root = path.Clean(cgroupPath), path.Clean(root)
	if cgroupPath == root {
		return "", true
	}
	if root == "/" {
		return strings.TrimPrefix(cgroupPath, "/"), true
	}
	if strings.HasPrefix(cgroupPath, root+"/") {
		return strings.TrimPrefix(cgroupPath, root+"/"), true
	}
	return "", false
}

func unescapeMountField(field string) (string, error) {
	var result strings.Builder
	for i := 0; i < len(field); i++ {
		if field[i] != '\\' {
			result.WriteByte(field[i])
			continue
		}
		if i+3 >= len(field) {
			return "", fmt.Errorf("invalid mount path escape")
		}
		value, err := strconv.ParseUint(field[i+1:i+4], 8, 8)
		if err != nil {
			return "", err
		}
		result.WriteByte(byte(value))
		i += 3
	}
	return result.String(), nil
}
