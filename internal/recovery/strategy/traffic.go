package strategy

import "github.com/Drafteame/draft-deploy/internal/recovery/model"

// ClassifyTraffic is the rule that decides whether the blue version of a function has traffic:
// it is LOW when the baseline window has no datapoints or fewer invocations than
// minInvocations. It is the one rule of alias.Controller.Baseline (which persists the result in
// model.FunctionRow.TrafficClass, contract-11) and of the plan of a service.
func ClassifyTraffic(datapoints int, invocations, minInvocations float64) model.TrafficClass {
	if datapoints == 0 || invocations < minInvocations {
		return model.TrafficLow
	}
	return model.TrafficWithTraffic
}
