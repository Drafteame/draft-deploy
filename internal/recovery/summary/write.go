package summary

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Write writes the JSON summary to path atomically: a temporary file in the same directory, then a rename, so a reader
// never sees half a file.
func Write(path string, s Summary) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("encode deploy summary: %w", err)
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".draft-deploy-summary-*.tmp")
	if err != nil {
		return fmt.Errorf("deploy summary: %w", err)
	}
	defer os.Remove(tmp.Name()) // a no-op once the rename has moved it
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return fmt.Errorf("deploy summary: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("deploy summary: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("deploy summary: %w", err)
	}
	return nil
}

// AppendMarkdown appends the rendered summary to the file GitHub Actions names in GITHUB_STEP_SUMMARY.
func AppendMarkdown(path string, s Summary) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("deploy summary: %w", err)
	}
	if _, err := f.WriteString(Markdown(s) + "\n"); err != nil {
		f.Close()
		return fmt.Errorf("deploy summary: %w", err)
	}
	return f.Close()
}
