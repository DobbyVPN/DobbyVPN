package outline

import (
	"context"
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"
	"time"

	"core/log"
)

type relay527Key struct{}
type relay527Trace struct {
	tag   string
	start time.Time
}

var synthetic527 = regexp.MustCompile(`^l[a-z0-9-]{1,14}x-[46]-[0-9a-f]{32}\.example\.com\.$`)

func trace527For(name string) *relay527Trace {
	name = strings.ToLower(name)
	if !synthetic527.MatchString(name) {
		return nil
	}
	sum := sha256.Sum256([]byte(name))
	return &relay527Trace{fmt.Sprintf("%x", sum[:8]), time.Now()}
}
func (r *relay527Trace) mark(n, stage string) {
	if r != nil {
		log.Infof(Category, "relay527 tag=%s net=%s step=%s us=%d", r.tag, n, stage, time.Since(r.start).Microseconds())
	}
}
func from527(ctx context.Context) *relay527Trace {
	r, _ := ctx.Value(relay527Key{}).(*relay527Trace)
	return r
}
