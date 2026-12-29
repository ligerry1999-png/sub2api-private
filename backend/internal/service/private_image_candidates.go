package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	_ "golang.org/x/image/webp"
)

// A provider may return alternatives to a single requested output. Never
// collapse an actual batch, or let one broken alternative poison a good one.
func (d *openAIImagesResultDeliveryOptions) selectSingle(body []byte) bool {
	return d.Requested == 1 && (len(gjson.GetBytes(body, "data").Array()) > 1 || d.PreserveSource)
}

func validImageCandidate(raw []byte, size string) bool {
	if len(raw) == 0 || int64(len(raw)) > openAIImageMaxDownloadBytes || !isBackfillImageContent(raw) {
		return false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 40_000_000/cfg.Height {
		return false
	}
	if w, h, ok := parseImageBillingDimensions(size); ok && math.Abs(float64(cfg.Width)/float64(cfg.Height)*float64(h)/float64(w)-1) > 0.032 {
		return false
	}
	_, _, err = image.Decode(bytes.NewReader(raw))
	return err == nil
}

// A receipt can only help the same live attempt. Do not resurrect an old
// job outside of the normal usage, logging and billing transaction.
func (d *openAIImagesResultDeliveryOptions) originalReceipt(body []byte) []byte {
	source, found, err := readImageDeliverySource(d.DataDir, d.JobID)
	if err != nil || !found || source.AccountID != d.AccountID || source.BaseURL != d.BaseURL {
		return nil
	}
	if age := time.Since(source.CreatedAt); age < 0 || age > orderedImageDeliveryBudget {
		return nil
	}
	compact, err := json.Marshal(json.RawMessage(body))
	if err != nil || !bytes.Equal(compact, source.Response) {
		return nil
	}
	return source.Response
}

func (d *openAIImagesResultDeliveryOptions) chooseOriginal(body []byte, maxBytes int64) ([]byte, map[string][]byte, error) {
	parent := d.Context
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, orderedImageDeliveryBudget)
	defer cancel()
	items := gjson.GetBytes(body, "data").Array()
	size := ""
	if len(items) > 1 {
		size = d.Size
	}
	for round, delay := range []time.Duration{0, 2 * time.Second, 6 * time.Second} {
		if round > 0 {
			if !d.PreserveSource || d.originalReceipt(body) == nil {
				break
			}
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-time.After(delay):
			}
			saved := d.originalReceipt(body)
			if saved == nil {
				break
			}
			items = gjson.GetBytes(saved, "data").Array()
		}
		visited := make(map[string]bool)
		for _, item := range items {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			img, ok := imageLogResultFromJSON([]byte(item.Raw))
			if !ok {
				continue
			}
			var raw []byte
			var err error
			if img.Result != "" {
				if round != 0 {
					continue
				}
				raw, err = decodeOpenAIImageResultBase64(img.Result)
			} else {
				if visited[img.URL] || len(visited) >= 8 {
					continue
				}
				visited[img.URL] = true
				if d.FetchCandidate != nil {
					budget := 20 * time.Second
					if len(items) == 1 && round == 0 {
						budget = openAIImageURLDownloadTimeout
					}
					attempt, stop := context.WithTimeout(ctx, budget)
					raw, err = d.FetchCandidate(attempt, img.URL)
					stop()
				} else if d.FetchURL != nil {
					raw, err = d.FetchURL(img.URL)
				} else {
					continue
				}
			}
			if err != nil || int64(len(raw)) > maxBytes || !validImageCandidate(raw, size) {
				continue
			}
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			selected, err := sjson.SetRawBytes(body, "data", []byte("["+item.Raw+"]"))
			return selected, map[string][]byte{img.URL: raw}, err
		}
		if len(visited) == 0 {
			break
		}
	}
	return nil, nil, errors.New("no usable image in original delivery")
}
