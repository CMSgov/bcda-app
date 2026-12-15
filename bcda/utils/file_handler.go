package utils

import "os"

// CreateDir creates path and any missing parents with default 0744 permissions.
func CreateDir(path string) error {
	return CreateDirWithPerm(path, 0744)
}

// CreateDirWithPerm creates path and any missing parents with the given permissions if it does not already exist.
func CreateDirWithPerm(path string, perm os.FileMode) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if err = os.MkdirAll(path, perm); err != nil {
			return err
		}
		return nil
	} else if err != nil {
		return err
	}
	return nil
}
