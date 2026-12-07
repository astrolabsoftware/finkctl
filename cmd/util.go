package cmd

import (
	"context"
	"log/slog"
)

// getFinkTopics returns the Kafka topics of the broker whose names start with
// prefix, sorted.
func getFinkTopics(ctx context.Context, k kafkaClient, prefix string) ([]string, error) {
	topics, err := k.topics(ctx)
	if err != nil {
		return nil, err
	}
	finkTopics := finkTopics(prefix, topics)
	slog.Debug("List of fink topics", "topics", finkTopics)
	return finkTopics, nil
}
