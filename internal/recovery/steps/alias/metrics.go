package alias

import (
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
)

func metricDimensions(function, alias, version string) []cwtypes.Dimension {
	return []cwtypes.Dimension{
		{Name: aws.String("FunctionName"), Value: aws.String(function)},
		{Name: aws.String("ExecutedVersion"), Value: aws.String(version)},
		{Name: aws.String("Resource"), Value: aws.String(function + ":" + alias)},
	}
}

func metricQuery(name string, dims []cwtypes.Dimension, start, end time.Time, period int32) *cloudwatch.GetMetricStatisticsInput {
	return &cloudwatch.GetMetricStatisticsInput{
		Namespace:  aws.String("AWS/Lambda"),
		MetricName: aws.String(name),
		Dimensions: dims,
		StartTime:  aws.Time(start),
		EndTime:    aws.Time(end),
		Period:     aws.Int32(period),
		Statistics: []cwtypes.Statistic{cwtypes.StatisticSum},
	}
}
