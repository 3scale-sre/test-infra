// Command ingress is the edge Lambda: API Gateway HTTP API -> HMAC check -> SQS.
package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/sqs"

	"github.com/3scale-sre/test-infra/github-webhook-relay/internal/ingress"
)

// awsCallTimeout keeps the synchronous response well inside GitHub's 10 s window.
const awsCallTimeout = 3 * time.Second

type secretsManager struct {
	client *secretsmanager.Client
	arn    string
}

func (s secretsManager) Secret(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, awsCallTimeout)
	defer cancel()
	out, err := s.client.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: aws.String(s.arn)})
	if err != nil {
		return nil, err
	}
	if out.SecretString == nil {
		return nil, fmt.Errorf("secret has no SecretString")
	}
	// Prow's secret agent trims surrounding whitespace; do the same so the same
	// stored value validates identically on both sides.
	return bytes.TrimSpace([]byte(*out.SecretString)), nil
}

type sqsQueue struct {
	client *sqs.Client
	url    string
}

func (q sqsQueue) Send(ctx context.Context, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, awsCallTimeout)
	defer cancel()
	_, err := q.client.SendMessage(ctx, &sqs.SendMessageInput{
		QueueUrl:    aws.String(q.url),
		MessageBody: aws.String(string(body)),
	})
	return err
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	h, err := build(context.Background(), log)
	if err != nil {
		log.Error("startup failed", "error", err)
		os.Exit(1)
	}
	lambda.Start(func(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
		return h.Handle(ctx, req), nil
	})
}

func build(ctx context.Context, log *slog.Logger) (*ingress.Handler, error) {
	queueURL, err := required("QUEUE_URL")
	if err != nil {
		return nil, err
	}
	secretARN, err := required("WEBHOOK_SECRET_ARN")
	if err != nil {
		return nil, err
	}
	maxBody, err := intEnv("MAX_BODY_BYTES", ingress.DefaultMaxBody)
	if err != nil {
		return nil, err
	}
	maxMessage, err := intEnv("MAX_MESSAGE_BYTES", ingress.DefaultMaxMessage)
	if err != nil {
		return nil, err
	}
	route := os.Getenv("ROUTE_PATH")
	if route == "" {
		route = ingress.DefaultRoute
	}
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, err
	}
	return &ingress.Handler{
		Secrets:    secretsManager{client: secretsmanager.NewFromConfig(cfg), arn: secretARN},
		Queue:      sqsQueue{client: sqs.NewFromConfig(cfg), url: queueURL},
		Route:      route,
		MaxBody:    maxBody,
		MaxMessage: maxMessage,
		Log:        log,
	}, nil
}

func required(name string) (string, error) {
	v := os.Getenv(name)
	if v == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	return v, nil
}

func intEnv(name string, def int) (int, error) {
	v := os.Getenv(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer, got %q", name, v)
	}
	return n, nil
}
