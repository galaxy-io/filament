package sink

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
)

const baseRetryDelay = 100 * time.Millisecond

// publishMessages sends entries in SendMessageBatch chunks of at most 10 entries
// and 1 MiB total payload. Partial failures are retried in-order before
// advancing to the next batch so FIFO group ordering is preserved.
func (s *Sink) publishMessages(ctx context.Context, entries []encodedEntry) error {
	if len(entries) == 0 {
		return ctx.Err()
	}
	sentAny := false
	for start := 0; start < len(entries); {
		end := nextBatchEnd(entries, start)
		chunk := entries[start:end]
		if err := s.sendChunk(ctx, chunk, &sentAny); err != nil {
			if sentAny {
				s.uncertain = errors.Join(errors.New("sqs sink: partial batch published"), err)
				return s.uncertain
			}
			return err
		}
		start = end
	}
	return nil
}

func nextBatchEnd(entries []encodedEntry, start int) int {
	totalBytes := 0
	end := start
	for end < len(entries) && end-start < maxBatchEntries {
		if totalBytes+entries[end].size > maxMessageBytes {
			break
		}
		totalBytes += entries[end].size
		end++
	}
	if end == start {
		// Individual entries are already validated <= maxMessageBytes in encode().
		return start + 1
	}
	return end
}

func (s *Sink) sendChunk(ctx context.Context, chunk []encodedEntry, sentAny *bool) error {
	pending := make([]types.SendMessageBatchRequestEntry, len(chunk))
	for i := range chunk {
		pending[i] = chunk[i].entry
	}

	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		reqCtx, cancel := context.WithTimeout(ctx, s.cfg.timeout)
		resp, err := s.client.SendMessageBatch(reqCtx, &sqs.SendMessageBatchInput{
			QueueUrl: aws.String(s.cfg.queueURL),
			Entries:  pending,
		})
		cancel()

		if err == nil {
			if len(resp.Successful) > 0 {
				*sentAny = true
			}
			if len(resp.Failed) == 0 {
				return nil
			}
			retryEntries, nonRetryErr := filterFailedEntries(pending, resp.Failed)
			if nonRetryErr != nil {
				return nonRetryErr
			}
			if attempt >= s.cfg.maxRetries {
				return fmt.Errorf("sqs sink: SendMessageBatch failed after %d retries (%d entries remaining, first code %s: %s)",
					s.cfg.maxRetries, len(resp.Failed), aws.ToString(resp.Failed[0].Code), aws.ToString(resp.Failed[0].Message))
			}
			pending = retryEntries
		} else {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if attempt >= s.cfg.maxRetries {
				return fmt.Errorf("sqs sink: SendMessageBatch failed after %d retries: %w", s.cfg.maxRetries, err)
			}
		}

		delay := min(baseRetryDelay<<attempt, 5*time.Second)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func filterFailedEntries(sent []types.SendMessageBatchRequestEntry, failed []types.BatchResultErrorEntry) ([]types.SendMessageBatchRequestEntry, error) {
	byID := make(map[string]types.SendMessageBatchRequestEntry, len(sent))
	for _, e := range sent {
		byID[aws.ToString(e.Id)] = e
	}
	retry := make([]types.SendMessageBatchRequestEntry, 0, len(failed))
	for _, f := range failed {
		code := aws.ToString(f.Code)
		if f.SenderFault && !isRetryableCode(code) {
			return nil, fmt.Errorf("sqs sink: SendMessageBatch rejected entry %q (%s): %s",
				aws.ToString(f.Id), code, aws.ToString(f.Message))
		}
		if entry, ok := byID[aws.ToString(f.Id)]; ok {
			retry = append(retry, entry)
		}
	}
	if len(retry) == 0 {
		return nil, fmt.Errorf("sqs sink: SendMessageBatch returned %d failed entries without matching IDs", len(failed))
	}
	return retry, nil
}

func isRetryableCode(code string) bool {
	switch code {
	case "RequestThrottled", "ThrottlingException", "OverLimit", "ServiceUnavailable", "InternalError":
		return true
	default:
		return false
	}
}
