package clock

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
	// The image has no time zones of its own.
	_ "time/tzdata"
)

// CheckZone returns an error if TZ names a time zone that isn't known. Go would silently use UTC then.
func CheckZone() error {
	name := strings.TrimPrefix(os.Getenv("TZ"), ":")
	if name == "" {
		return nil
	}
	var err error
	if filepath.IsAbs(name) {
		var data []byte
		if data, err = os.ReadFile(name); err == nil {
			_, err = time.LoadLocationFromTZData(name, data)
		}
	} else {
		_, err = time.LoadLocation(name)
	}
	// LoadLocation knows Local, but TZ doesn't.
	if err != nil || name == "Local" {
		return errors.New("TZ must be the name of a time zone, such as Europe/Bucharest")
	}
	return nil
}
