package twin

import (
	"context"
	"os"
	"path/filepath"
)

// DirShots keeps step pictures as files in a folder and hands the model each numbered picture as a data: URL, so
// nothing has to be uploaded anywhere but to the model itself.
type DirShots struct {
	Dir string
}

// Keep writes the picture to Dir/name and returns that path.
func (d DirShots) Keep(_ context.Context, name string, png []byte) (string, error) {
	path := filepath.Join(d.Dir, filepath.Base(name))
	if err := os.MkdirAll(d.Dir, 0o755); err != nil {
		return "", err
	}
	return path, os.WriteFile(path, png, 0o644)
}

// ForModel returns the picture as a data: URL.
func (d DirShots) ForModel(_ context.Context, _ string, png []byte) (string, func(), error) {
	return DataURL(png), func() {}, nil
}

// Kept returns a kept picture as a data: URL.
func (d DirShots) Kept(_ context.Context, key string) (string, error) {
	png, err := os.ReadFile(key)
	if err != nil {
		return "", err
	}
	return DataURL(png), nil
}
