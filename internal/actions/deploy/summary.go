package deploy

import (
	"fmt"
	"time"

	"github.com/Drafteame/draft-deploy/internal/pkg/format"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
)

func printSummary(results []*functionResult, total time.Duration) {
	succeeded, failed, created, skipped := 0, 0, 0, 0

	for _, r := range results {
		if r.skipped {
			skipped++
			continue
		}
		if r.err != nil {
			failed++
			continue
		}

		succeeded++
		if r.created {
			created++
		}
	}

	deployed := len(results) - skipped
	switch {
	case failed > 0:
		log.Warnf("Deploy: %d/%d functions succeeded, %d failed, %d skipped (total: %s)",
			succeeded, deployed, failed, skipped, format.Duration(total))
	case deployed == 0:
		log.Infof("Deploy complete: no functions deployed (%d skipped)", skipped)
	case created == deployed:
		log.Infof("Deploy complete: %d/%d functions created, %d skipped (total: %s)",
			deployed, deployed, skipped, format.Duration(total))
	case created > 0:
		log.Infof("Deploy complete: %d/%d functions (%d created), %d skipped (total: %s)",
			succeeded, deployed, created, skipped, format.Duration(total))
	default:
		log.Infof("Deploy complete: %d/%d functions, %d skipped (total: %s)",
			succeeded, deployed, skipped, format.Duration(total))
	}

	maxKeyLen := 0
	for _, r := range results {
		maxKeyLen = max(maxKeyLen, len(r.funcKey))
	}

	for _, r := range results {
		if r.skipped {
			log.Infof("⊘ %-*s  skipped: %s", maxKeyLen, r.funcKey, r.skipReason)
			continue
		}
		if r.err != nil {
			log.Errorf("✘ %-*s  %s", maxKeyLen, r.funcKey, r.err)
			continue
		}

		tag := ""
		if r.created {
			tag = "  (created)"
		}

		log.Successf("✔ %-*s  v%-4s  %-9s  deploy: %s%s",
			maxKeyLen, r.funcKey,
			r.version,
			format.Size(r.codeSize),
			format.Duration(r.duration),
			tag,
		)

		configLine := fmt.Sprintf("memory: %d MB, timeout: %ds, arch: %s",
			r.memorySize, r.timeout, r.arch)
		configLine += fmt.Sprintf(", source: %s", r.source)

		if r.reserved != nil {
			configLine += fmt.Sprintf(", reserved: %d", *r.reserved)
		}

		if r.provisioned != nil {
			configLine += fmt.Sprintf(", provisioned: %d", *r.provisioned)
		}

		log.Infof("  ↳ %s", configLine)

		if r.created {
			if len(r.layers) > 0 {
				log.Infof("  ↳ layers: %s", format.LayerNames(r.layers))
			}

			for _, e := range r.events {
				log.Infof("  ↳ event: %s", e)
			}
		}
	}
}

func countErrors(results []*functionResult) int {
	count := 0

	for _, r := range results {
		if r.err != nil {
			count++
		}
	}

	return count
}

// formatEvents renders each event source as a short "type → target" line.
func formatEvents(events []map[string]any) []string {
	var result []string

	for _, event := range events {
		for eventType, cfg := range event {
			m, _ := cfg.(map[string]any)

			switch eventType {
			case "sqs", "kinesis":
				if arn, ok := m["arn"].(string); ok {
					result = append(result, fmt.Sprintf("%s → %s", eventType, format.ShortARN(arn)))
				}
			case "eventBridge":
				if name, ok := m["name"].(string); ok {
					result = append(result, fmt.Sprintf("eventBridge → %s", name))
				} else {
					result = append(result, "eventBridge rule")
				}
			case "schedule":
				if rate, ok := m["rate"].(string); ok {
					result = append(result, fmt.Sprintf("schedule → %s", rate))
				}
			}
		}
	}

	return result
}
