package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	cpuSampleInterval   = 200 * time.Millisecond
	logReadBytes        = 64 * 1024
	bytesPerGB          = 1 << 30
	aptBinary           = "/usr/bin/apt"
	aptTimeout          = 10 * time.Second
	aptUpgradableMarker = "[upgradable from:"
	serverTimeFormat    = "2006-01-02 15:04:05 MST"
)

// SystemStats holds the dashboard figures. A nil field is unavailable.
type SystemStats struct {
	CPUPercent     *int     `json:"cpu_percent"`
	MemoryPercent  *int     `json:"memory_percent"`
	DiskFreeGB     *float64 `json:"disk_free_gb"`
	Uptime         *string  `json:"uptime"`
	PackageUpdates *int     `json:"package_updates"`
	ServerTime     string   `json:"server_time"`
}

// CollectStats gathers the dashboard figures. Free disk space is reported for
// the filesystem holding diskPath.
func CollectStats(diskPath string) SystemStats {
	return SystemStats{
		CPUPercent:     cpuPercent(),
		MemoryPercent:  memoryPercent(),
		DiskFreeGB:     diskFreeGB(diskPath),
		Uptime:         uptime(),
		PackageUpdates: packageUpdates(),
		ServerTime:     time.Now().Format(serverTimeFormat),
	}
}

func cpuPercent() *int {
	before, err := os.ReadFile("/proc/stat")
	if err != nil {
		return nil
	}
	time.Sleep(cpuSampleInterval)
	after, err := os.ReadFile("/proc/stat")
	if err != nil {
		return nil
	}
	return cpuBusyPercent(string(before), string(after))
}

// cpuBusyPercent compares two /proc/stat samples.
func cpuBusyPercent(before string, after string) *int {
	idleBefore, totalBefore, errBefore := parseCPUTimes(before)
	idleAfter, totalAfter, errAfter := parseCPUTimes(after)
	if errBefore != nil || errAfter != nil || totalAfter <= totalBefore {
		return nil
	}
	return percent(1 - float64(idleAfter-idleBefore)/float64(totalAfter-totalBefore))
}

// parseCPUTimes returns idle and total jiffies from the aggregate first line.
func parseCPUTimes(stat string) (int64, int64, error) {
	firstLine, _, _ := strings.Cut(stat, "\n")
	fields := strings.Fields(firstLine)
	if len(fields) < 5 {
		return 0, 0, errors.New("unexpected /proc/stat format")
	}
	var idle, total int64
	for index, field := range fields[1:] {
		value, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			return 0, 0, err
		}
		total += value
		// Columns 3 and 4 are idle and iowait.
		if index == 3 || index == 4 {
			idle += value
		}
	}
	return idle, total, nil
}

func memoryPercent() *int {
	meminfo, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return nil
	}
	return memoryUsedPercent(string(meminfo))
}

// memoryUsedPercent computes used memory from MemAvailable in /proc/meminfo.
func memoryUsedPercent(meminfo string) *int {
	values := map[string]float64{}
	for _, line := range splitLines(meminfo) {
		name, rest, _ := strings.Cut(line, ":")
		fields := strings.Fields(rest)
		if (name != "MemTotal" && name != "MemAvailable") || len(fields) == 0 {
			continue
		}
		value, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			return nil
		}
		values[name] = value
	}
	available, found := values["MemAvailable"]
	if !found || values["MemTotal"] <= 0 {
		return nil
	}
	return percent(1 - available/values["MemTotal"])
}

func percent(fraction float64) *int {
	value := int(math.Round(100 * fraction))
	return &value
}

func diskFreeGB(path string) *float64 {
	var stats syscall.Statfs_t
	if err := syscall.Statfs(path, &stats); err != nil {
		return nil
	}
	freeBytes := float64(stats.Bavail) * float64(stats.Bsize)
	value := math.Round(freeBytes/bytesPerGB*10) / 10
	return &value
}

func uptime() *string {
	content, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return nil
	}
	firstField, _, _ := strings.Cut(string(content), " ")
	seconds, err := strconv.ParseFloat(firstField, 64)
	if err != nil {
		return nil
	}
	text := formatDuration(int(seconds))
	return &text
}

// formatDuration formats seconds as days, hours and minutes, leaving out zero
// parts. Anything under a minute reads "0 minutes".
func formatDuration(totalSeconds int) string {
	totalMinutes := max(totalSeconds, 0) / 60
	amounts := []struct {
		count int
		unit  string
	}{
		{totalMinutes / (24 * 60), "day"},
		{totalMinutes / 60 % 24, "hour"},
		{totalMinutes % 60, "minute"},
	}
	var parts []string
	for _, amount := range amounts {
		switch {
		case amount.count == 1:
			parts = append(parts, "1 "+amount.unit)
		case amount.count > 1:
			parts = append(parts, fmt.Sprintf("%d %ss", amount.count, amount.unit))
		}
	}
	if len(parts) == 0 {
		return "0 minutes"
	}
	return strings.Join(parts, ", ")
}

// packageUpdates counts upgradable packages from apt's local lists, which are as
// current as the last apt update. It returns nil when apt is missing or fails.
func packageUpdates() *int {
	if _, err := os.Stat(aptBinary); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), aptTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, aptBinary, "list", "--upgradable")
	// A fixed environment keeps the output in English and app secrets out of the child process.
	command.Env = []string{"LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	command.WaitDelay = time.Second
	output, err := command.Output()
	if err != nil {
		slog.Warn("package_updates_failed", "error", err)
		return nil
	}
	count := strings.Count(string(output), aptUpgradableMarker)
	return &count
}

// TailLines returns up to lineCount lines from the end of a log file, reading at
// most the last 64 KiB. It returns an empty slice when the file is unreadable.
func TailLines(logFile string, lineCount int) []string {
	content, err := readTail(logFile)
	if err != nil {
		slog.Warn("log_read_failed", "path", logFile, "error", err)
		return []string{}
	}
	lines := splitLines(strings.ToValidUTF8(string(content), "\uFFFD"))
	tail := []string{}
	for _, line := range lines[max(0, len(lines)-lineCount):] {
		tail = append(tail, strings.TrimSuffix(line, "\r"))
	}
	return tail
}

func readTail(logFile string) ([]byte, error) {
	file, err := os.Open(logFile)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if _, err := file.Seek(max(0, info.Size()-logReadBytes), io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(file, logReadBytes))
}
