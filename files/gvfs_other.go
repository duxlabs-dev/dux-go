//go:build !linux

package files

import "errors"

func isGvfsMountPath(string) bool { return false }

func gvfsEnumerate(*builder, string) ([]Entry, error) {
	return nil, errors.New("gvfs requires linux")
}

func (*builder) gvfsStat(string) (Entry, error) {
	return Entry{}, errors.New("gvfs requires linux")
}

func (*Service) gvfsCount(string, bool) Count { return Count{} }

type gvfsStatCache struct{}

func newGvfsStatCache() *gvfsStatCache { return &gvfsStatCache{} }

func (*gvfsStatCache) do(string, func() (Entry, error)) (Entry, error) {
	return Entry{}, errors.New("gvfs requires linux")
}
