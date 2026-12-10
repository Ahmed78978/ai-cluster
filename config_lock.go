package main

import (
	"fmt"
	"os"
)

// Serialize changes from enrollment and other controller commands.
func withControllerWrite(path string, update func() error) error {
	file, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open controller lock: %w", err)
	}
	defer file.Close()
	if err := lockController(file); err != nil {
		return fmt.Errorf("lock controller: %w", err)
	}
	return update()
}
