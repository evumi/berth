//go:build !linux

package vip

// NewNetlink is unavailable off linux; the forwarder falls back to not using VIPs.
func NewNetlink(name string) (Link, error) {
	if err := validLinkName(name); err != nil {
		return nil, err
	}
	return nil, ErrUnsupported
}
