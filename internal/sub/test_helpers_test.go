package sub

import (
	"context"
	"time"

	"github.com/v0dol4zik/ratbox/internal/model"
)

func FetchSub(raw string, timeout time.Duration, proxy, device string) (*FetchResult, error) {
	return FetchSubContext(context.Background(), raw, timeout, proxy, device)
}

func Fetch(raw string, timeout time.Duration, proxy, device string) ([]*model.Node, error) {
	res, err := FetchSub(raw, timeout, proxy, device)
	if err != nil {
		return nil, err
	}
	return res.Nodes, nil
}

func ParseSubscriptionBody(body string) ([]*model.Node, error) {
	report, err := ParseSubscriptionBodyReport(body)
	return report.Nodes, err
}

func ParseClashYAML(body string) ([]*model.Node, error) {
	report, err := ParseClashYAMLReport(body)
	return report.Nodes, err
}
