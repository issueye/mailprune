// Package paths resolves the data directory and every file the process writes.
package paths

import (
	"os"
	"path/filepath"
)

// Dirs is the resolved set of files and directories for one data root.
// The whole root is the backup unit: database, secret key and attachments.
type Dirs struct {
	Data        string
	DB          string
	SecretKey   string
	Config      string
	Logs        string
	LogFile     string
	Attachments string
}

// Resolve turns a data directory into the full set of paths.
// Precedence: MAILPRUNE_DATA_DIR, then dataDir, then "data" beside the executable.
func Resolve(dataDir string) Dirs {
	root := os.Getenv("MAILPRUNE_DATA_DIR")
	if root == "" {
		root = dataDir
	}
	if root == "" {
		root = filepath.Join(ExecutableDir(), "data")
	}
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	logs := filepath.Join(root, "logs")
	return Dirs{
		Data:        root,
		DB:          filepath.Join(root, "mailprune.db"),
		SecretKey:   filepath.Join(root, ".secret.key"),
		Config:      filepath.Join(root, "config.json"),
		Logs:        logs,
		LogFile:     filepath.Join(logs, "mailprune.log"),
		Attachments: filepath.Join(root, "attachments"),
	}
}

// ExecutableDir returns the directory of the running executable.
func ExecutableDir() string {
	exe, err := os.Executable()
	if err != nil {
		if wd, err2 := os.Getwd(); err2 == nil {
			return wd
		}
		return "."
	}
	return filepath.Dir(exe)
}
