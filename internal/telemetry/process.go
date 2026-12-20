package telemetry

import (
	"encoding/xml"
	"os"
	"os/user"
	"path"
	"strconv"
	"strings"
)

type GPUProcess struct {
	User       string  `json:"user,omitempty"`
	Name       string  `json:"name,omitempty"`
	MemoryUsed float64 `json:"memory_used_mb"`
}

type processList struct {
	Message string `xml:",chardata"` // e.g. "N/A" instead of an empty list
	Entries []struct {
		PID    string `xml:"pid"`
		Name   string `xml:"process_name"`
		Memory string `xml:"used_memory"`
	} `xml:"process_info"`
}

func addGPUProcesses(gpus []GPU, data []byte) {
	var report struct {
		Cards []struct {
			UUID      string       `xml:"uuid"`
			Processes *processList `xml:"processes"`
		} `xml:"gpu"`
	}
	if xml.Unmarshal(data, &report) != nil {
		return
	}
	byUUID := make(map[string]*processList)
	for _, card := range report.Cards {
		byUUID[strings.TrimSpace(card.UUID)] = card.Processes
	}
	for i := range gpus {
		g := &gpus[i]
		list := byUUID[g.uuid]
		if g.uuid == "" || g.uuid == "N/A" || list == nil {
			continue
		}
		g.NoProcesses = len(list.Entries) == 0 && strings.TrimSpace(list.Message) == ""
		g.TopProcess = list.topProcess()
	}
}

func (list *processList) topProcess() *GPUProcess {
	best, maxUsed := -1, -1.0
	for i, entry := range list.Entries {
		value, ok := strings.CutSuffix(strings.TrimSpace(entry.Memory), "MiB")
		if !ok {
			continue
		}
		if used := number(value); used != nil && *used > maxUsed {
			best, maxUsed = i, *used
		}
	}
	if best < 0 {
		return nil
	}
	entry := list.Entries[best]
	p := &GPUProcess{MemoryUsed: maxUsed}
	// Only resolve the winning PID locally. Never read or send command lines.
	if pid, err := strconv.Atoi(strings.TrimSpace(entry.PID)); err == nil && pid > 0 {
		if data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status"); err == nil {
			p.User, p.Name = processIdentity(string(data))
		}
	}
	if p.Name == "" {
		// The process may have exited or /proc may be restricted.
		if fields := strings.Fields(entry.Name); len(fields) > 0 && fields[0] != "N/A" {
			p.Name = fields[0]
		}
	}
	if p.Name != "" {
		p.Name = path.Base(strings.ReplaceAll(p.Name, `\`, "/"))
		if name := []rune(p.Name); len(name) > 15 {
			p.Name = string(name[:14]) + "…"
		}
	}
	return p
}

func processIdentity(status string) (username, name string) {
	for line := range strings.SplitSeq(status, "\n") {
		if value, ok := strings.CutPrefix(line, "Name:"); ok {
			name = strings.TrimSpace(value)
		}
		if value, ok := strings.CutPrefix(line, "Uid:"); ok {
			ids := strings.Fields(value)
			if len(ids) >= 2 {
				uid := ids[1] // effective UID
				username = "UID " + uid
				if account, err := user.LookupId(uid); err == nil {
					username = account.Username
				}
			}
		}
	}
	return username, name
}
