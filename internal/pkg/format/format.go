// Package format renders sizes, durations and AWS identifiers for terminal output.
package format

import (
	"fmt"
	"strings"
	"time"
)

// Size renders a byte count as KB or MB.
func Size(bytes int) string {
	const mb = 1024 * 1024
	const kb = 1024

	if bytes >= mb {
		return fmt.Sprintf("%.1f MB", float64(bytes)/float64(mb))
	}

	return fmt.Sprintf("%.1f KB", float64(bytes)/float64(kb))
}

// Duration renders d as "Xm Ys" above a minute, "X.Ys" below.
func Duration(d time.Duration) string {
	if d >= time.Minute {
		m := int(d.Minutes())
		s := int(d.Seconds()) % 60
		return fmt.Sprintf("%dm %ds", m, s)
	}

	return fmt.Sprintf("%.1fs", d.Seconds())
}

// LayerNames renders layer ARNs as a comma-separated "name:version" list.
func LayerNames(arns []string) string {
	names := make([]string, len(arns))

	for i, arn := range arns {
		parts := strings.Split(arn, ":")
		if len(parts) >= 8 {
			names[i] = parts[6] + ":" + parts[7]
		} else {
			names[i] = arn
		}
	}

	return strings.Join(names, ", ")
}

// ShortARN extracts the resource name from an ARN string.
func ShortARN(arn string) string {
	parts := strings.Split(arn, ":")
	if len(parts) > 0 {
		return parts[len(parts)-1]
	}

	return arn
}
