package strategy

import "github.com/Drafteame/draft-deploy/internal/recovery/model"

// ClassifyTraffic is the rule that decides whether the blue version of a function has traffic: it is LOW when the
// traffic lookback has no datapoints or fewer invocations than required, where required is minInvocations or, in strict
// stages only, RequiredBlueInvocations (the blue rate from which the new version can reach minInvocations within the cap
// of the first stage). It is the one rule of alias.Controller.Baseline (which persists the result in
// model.FunctionRow.TrafficClass, contract-11) and of the plan of a service.
func ClassifyTraffic(datapoints int, invocations, required float64) model.TrafficClass {
	if datapoints == 0 || invocations < required {
		return model.TrafficLow
	}
	return model.TrafficWithTraffic
}
