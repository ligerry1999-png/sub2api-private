package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

const orderedImageDeliveryBudget = 120 * time.Second
const orderedImageObservationLimit = 20 * time.Minute

// The worker never receives Gin, a response writer, billing hooks or permission
// to publish files. Only the foreground can accept the result and commit it.
type orderedImagePayload struct {
	body        []byte
	err         error
	downloads   map[string][]byte
	deliveryErr error
	ready       time.Time
}

type orderedImageWait struct {
	headers  time.Time
	cancel   context.CancelFunc
	log      *zap.Logger
	fetch    func(string) ([]byte, error)
	backfill func([]byte) []byte
	maxBytes int64
}

func (w *orderedImageWait) receive(reader io.ReadCloser, delivery *openAIImagesResultDeliveryOptions) (orderedImagePayload, error) {
	deadline := w.headers.Add(orderedImageDeliveryBudget)
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	result := make(chan orderedImagePayload, 1)
	receipt := make(chan []byte)
	ack := make(chan error, 1)
	abandoned := make(chan struct{})
	fileURL := delivery != nil
	var options openAIImagesResultDeliveryOptions
	if fileURL {
		options = *delivery
		if options.Context == nil {
			options.Context = context.Background()
		}
		options.FetchURL = w.fetch
	}
	go func() {
		// Bound the detached POST and all guarded GETs, including a peer
		// that sends occasional bytes but never finishes the HTTP body.
		stop := time.AfterFunc(time.Until(w.headers.Add(orderedImageObservationLimit)), w.cancel)
		defer stop.Stop()
		defer w.cancel()
		defer func() { _ = reader.Close() }()
		body, err := readUpstreamResponseBodyLimited(reader, w.maxBytes)
		p := orderedImagePayload{body: body, err: err}
		if err == nil && gjson.ValidBytes(body) && orderedImageRefusal(body) == nil && !transientOpenAIImagesBusinessFailure(body) {
			if fileURL && !emptyOpenAIImagesResult(body) {
				// A late result must never replace a newer account's receipt.
				select {
				case receipt <- body:
					p.deliveryErr = <-ack
				case <-abandoned:
				}
				if p.deliveryErr == nil {
					if options.selectSingle(body) {
						deadlineCtx, stop := context.WithDeadline(options.Context, deadline)
						options.Context = deadlineCtx
						p.body, p.downloads, p.deliveryErr = options.chooseOriginal(body, w.maxBytes)
						stop()
						if p.deliveryErr != nil {
							p.body = body
						}
					} else {
						p.prepareDownloads(w)
					}
				}
			} else if !fileURL && w.backfill != nil {
				p.body = w.backfill(body)
			}
		}
		p.ready = time.Now()
		result <- p
	}()
	stage := "body"
	for {
		select {
		case body := <-receipt:
			stage = "download"
			if time.Now().Before(deadline) {
				ack <- preserveImageDeliveryReceipt(body, delivery)
				continue
			}
			ack <- nil
		case p := <-result:
			if !p.ready.After(deadline) {
				if delivery != nil {
					delivery.PreserveSource = false
					delivery.FetchURL = p.cachedDownload
				}
				return p, nil
			}
			result <- p
		case <-timer.C:
		}
		close(abandoned)
		w.log.Warn("openai.images.delivery_timeout", zap.String("stage", stage),
			zap.Int64("budget_seconds", int64(orderedImageDeliveryBudget/time.Second)))
		go func() {
			p := <-result
			count := p.validImages()
			state := "unconfirmed"
			if count > 0 {
				state = "unused"
			}
			w.log.Warn("openai.images.late_result", zap.String("late_state", state),
				zap.Int("image_count", count), zap.Int64("elapsed_ms", p.ready.Sub(w.headers).Milliseconds()))
		}()
		return orderedImagePayload{}, &UpstreamFailoverError{
			StatusCode: http.StatusGatewayTimeout, Source: "private_image_delivery_timeout",
		}
	}
}

// Keep URL downloads private and bounded until the entire response is ready.
// Replay from memory in the normal file publisher, never GET a URL twice.
func (p *orderedImagePayload) prepareDownloads(w *orderedImageWait) {
	var total int64
	p.downloads = make(map[string][]byte)
	for _, item := range gjson.GetBytes(p.body, "data").Array() {
		img, ok := imageLogResultFromJSON([]byte(item.Raw))
		if !ok {
			break
		}
		if img.Result != "" || w.fetch == nil {
			continue
		}
		if _, exists := p.downloads[img.URL]; exists {
			continue
		}
		raw, err := w.fetch(img.URL)
		if err != nil {
			p.deliveryErr = err
			return
		}
		total += int64(len(raw))
		if total > w.maxBytes {
			p.deliveryErr = fmt.Errorf("image downloads exceed %d bytes", w.maxBytes)
			return
		}
		p.downloads[img.URL] = raw
	}
}

func (p *orderedImagePayload) cachedDownload(url string) ([]byte, error) {
	if raw, ok := p.downloads[strings.TrimSpace(url)]; ok {
		return raw, nil
	}
	return nil, errors.New("image download unavailable")
}

func (p *orderedImagePayload) validImages() int {
	if p.err != nil || !gjson.ValidBytes(p.body) || orderedImageRefusal(p.body) != nil || transientOpenAIImagesBusinessFailure(p.body) {
		return 0
	}
	count := 0
	for _, item := range gjson.GetBytes(p.body, "data").Array() {
		img, ok := imageLogResultFromJSON([]byte(item.Raw))
		if !ok {
			continue
		}
		raw := p.downloads[img.URL]
		if img.Result != "" {
			var err error
			raw, err = decodeOpenAIImageResultBase64(img.Result)
			if err != nil {
				continue
			}
		}
		if len(raw) > 0 && int64(len(raw)) <= openAIImageMaxDownloadBytes && isBackfillImageContent(raw) && detectedImageContentType(raw) != "" {
			count++
		}
	}
	return count
}
