package plan

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

func (r Result) HasChanges() bool { return len(r.Changes) > 0 }

func WriteJSON(w io.Writer, result Result) error {
	result.Schema = SchemaVersion
	redactResult(&result)
	result.Sort()
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(result)
}

func WriteHuman(w io.Writer, result Result) error {
	redactResult(&result)
	result.Sort()
	fmt.Fprintf(w, "Service: %s\nStage: %s\nAccount: %s\nRegion: %s\n", result.Header.Service, result.Header.Stage, result.Header.Account, result.Header.Region)
	for _, change := range result.Changes {
		fmt.Fprintf(w, "\n%s %s %s\n", change.Action, change.Resource.Type, change.Resource.Name)
		for _, diff := range change.Diffs {
			fmt.Fprintf(w, "  %s: %s → %s\n", diff.Field, display(diff.Observed), display(diff.Desired))
		}
	}
	if len(result.Unchanged) > 0 {
		_, _ = fmt.Fprintln(w)
		for _, resource := range result.Unchanged {
			_, _ = fmt.Fprintf(w, "UNCHANGED %s %s\n", resource.Type, resource.Name)
		}
	}
	if len(result.SkippedFunctions) > 0 {
		fmt.Fprintf(w, "\nSkipped (disabled for stage %s): %s\n", result.Header.Stage, strings.Join(result.SkippedFunctions, ", "))
	}
	if len(result.Warnings) > 0 {
		fmt.Fprintln(w, "\nWarnings:")
		for _, warning := range result.Warnings {
			fmt.Fprintf(w, "  %s: %s\n", warning.Code, warning.Message)
		}
	}
	if len(result.Verifications) > 0 {
		fmt.Fprintln(w, "\nVerified checks:")
		for _, verification := range result.Verifications {
			if verification.Supported {
				fmt.Fprintf(w, "  %s %s\n", verification.Resource.Type, verification.Field)
			}
		}
		unsupported := false
		for _, verification := range result.Verifications {
			if !verification.Supported {
				unsupported = true
				break
			}
		}
		if unsupported {
			fmt.Fprintln(w, "\nUnsupported checks:")
			for _, verification := range result.Verifications {
				if !verification.Supported {
					fmt.Fprintf(w, "  %s %s: %s\n", verification.Resource.Type, verification.Field, verification.Reason)
				}
			}
		}
	}
	if len(result.Errors) > 0 {
		fmt.Fprintln(w, "\nErrors:")
		for _, err := range result.Errors {
			fmt.Fprintf(w, "  %s\n", err.Error())
		}
	}
	return nil
}

func redactResult(result *Result) {
	for i := range result.Changes {
		for j := range result.Changes[i].Diffs {
			if result.Changes[i].Diffs[j].Field == "environment" {
				result.Changes[i].Diffs[j].Observed = redactValue(result.Changes[i].Diffs[j].Observed)
				result.Changes[i].Diffs[j].Desired = redactValue(result.Changes[i].Diffs[j].Desired)
			}
		}
	}
}

func redactValue(value any) any {
	if values, ok := value.(map[string]string); ok {
		result := map[string]string{}
		for key, value := range values {
			switch value {
			case "<absent>", "<added>", "<removed>", "<modified>":
				result[key] = value
			default:
				result[key] = "<redacted>"
			}
		}
		return result
	}
	if values, ok := value.(map[string]any); ok {
		result := map[string]any{}
		for key := range values {
			result[key] = "<redacted>"
		}
		return result
	}
	return "<redacted>"
}

func display(value any) string {
	if value == nil {
		return "<absent>"
	}
	if s, ok := value.(string); ok {
		return s
	}
	b, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return strings.TrimSpace(string(b))
}
