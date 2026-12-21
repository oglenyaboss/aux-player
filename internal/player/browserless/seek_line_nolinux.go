//go:build darwin || windows

package browserless

import "time"

func (p *Player) seekLineLocked(generation uint64, target time.Duration) error {
	return ErrSeekLineUnsupported
}
