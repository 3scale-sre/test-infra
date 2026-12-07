package forwarder

import (
	"context"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
)

const (
	// WaitSeconds is the SQS long-poll duration.
	WaitSeconds = 20
	// ReceiveTimeout must exceed the long poll so an empty poll is not an error.
	ReceiveTimeout = 35 * time.Second
)

// SQS implements Queue on an AWS SQS queue.
type SQS struct {
	Client *sqs.Client
	URL    string
}

// Receive long-polls for a single message.
func (q SQS) Receive(ctx context.Context) (*Message, error) {
	ctx, cancel := context.WithTimeout(ctx, ReceiveTimeout)
	defer cancel()
	out, err := q.Client.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{
		QueueUrl:                    aws.String(q.URL),
		MaxNumberOfMessages:         1,
		WaitTimeSeconds:             WaitSeconds,
		MessageSystemAttributeNames: []types.MessageSystemAttributeName{types.MessageSystemAttributeNameApproximateReceiveCount},
	})
	if err != nil {
		return nil, err
	}
	if len(out.Messages) == 0 {
		return nil, nil
	}
	m := out.Messages[0]
	return &Message{
		Body:         aws.ToString(m.Body),
		Handle:       aws.ToString(m.ReceiptHandle),
		ReceiveCount: m.Attributes[string(types.MessageSystemAttributeNameApproximateReceiveCount)],
	}, nil
}

// Delete acknowledges a message.
func (q SQS) Delete(ctx context.Context, handle string) error {
	_, err := q.Client.DeleteMessage(ctx, &sqs.DeleteMessageInput{
		QueueUrl:      aws.String(q.URL),
		ReceiptHandle: aws.String(handle),
	})
	return err
}
