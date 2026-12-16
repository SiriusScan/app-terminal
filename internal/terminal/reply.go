package terminal

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/SiriusScan/go-api/sirius/queue"
	"github.com/streadway/amqp"
)

// rabbitMQAddress matches the go-api SDK: RABBITMQ_URL, else the default
// Sirius broker address.
func rabbitMQAddress() string {
	if address := strings.TrimSpace(os.Getenv("RABBITMQ_URL")); address != "" {
		return address
	}
	return queue.SIRIUS_RABBITMQ
}

// publishReply publishes a protocol 2 reply to the default exchange with the
// caller's reply queue as routing key. It deliberately does not declare the
// queue (RPC reply-to semantics): when the caller has already given up and
// deleted its queue, the broker drops the reply instead of the engine
// re-creating an orphaned queue.
func publishReply(queueName string, correlationID string, message string) error {
	conn, err := amqp.Dial(rabbitMQAddress())
	if err != nil {
		return fmt.Errorf("connect to RabbitMQ: %w", err)
	}
	defer conn.Close()

	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("open channel: %w", err)
	}
	defer ch.Close()

	err = ch.Publish(
		"",        // default exchange
		queueName, // routing key = reply queue
		false,     // mandatory: unroutable replies are dropped
		false,     // immediate
		amqp.Publishing{
			ContentType:   "application/json",
			CorrelationId: correlationID,
			Timestamp:     time.Now(),
			Body:          []byte(message),
		})
	if err != nil {
		return fmt.Errorf("publish reply: %w", err)
	}
	return nil
}
