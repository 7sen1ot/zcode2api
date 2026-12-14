package update

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"zcode2api/internal/shared"
)

type UpdateState struct {
	Phase           string `json:"phase"`
	Version         string `json:"version,omitempty"`
	Message         string `json:"message,omitempty"`
	Downloaded      int64  `json:"downloaded,omitempty"`
	Total           int64  `json:"total,omitempty"`
	StartedAt       int64  `json:"started_at,omitempty"`
	FinishedAt      int64  `json:"finished_at,omitempty"`
	Deployment      string `json:"deployment,omitempty"`
	PreviousVersion string `json:"previous_version,omitempty"`
	BackupJob       string `json:"backup_job,omitempty"`
}

func UpdateBusy(phase string) bool {
	return phase == "queued" || phase == "downloading" || phase == "preparing" || phase == "applying" || phase == "restarting"
}

func ReadUpdateJSON(filename string, target any) error {
	file, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer file.Close()
	return json.NewDecoder(io.LimitReader(file, 2<<20)).Decode(target)
}

func WriteUpdateJSON(filename string, value any) error {
	if err := os.MkdirAll(filepath.Dir(filename), 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(filename), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := writeUpdateFile(file, value); err != nil {
		return err
	}
	return replaceUpdateState(func() error { return os.Rename(file.Name(), filename) })
}

func writeUpdateFile(file *os.File, value any) error {
	err := json.NewEncoder(file).Encode(value)
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func readRootUpdateJSON(root *os.Root, name string, target any) error {
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > 2<<20 {
		return fmt.Errorf("更新状态文件无效")
	}
	file, err := root.Open(name)
	if err != nil {
		return err
	}
	defer file.Close()
	return json.NewDecoder(io.LimitReader(file, 2<<20)).Decode(target)
}

func writeRootUpdateJSON(root *os.Root, name string, value any) error {
	temporary := ".state-" + shared.Random(8)
	file, err := root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(temporary)
	if err := writeUpdateFile(file, value); err != nil {
		return err
	}
	return replaceUpdateState(func() error { return root.Rename(temporary, name) })
}
