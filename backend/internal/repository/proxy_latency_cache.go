package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
)

const proxyLatencyKeyPrefix = "proxy:latency:"

func proxyLatencyKey(proxyID int64) string {
	return fmt.Sprintf("%s%d", proxyLatencyKeyPrefix, proxyID)
}

type proxyLatencyCache struct {
	rdb *redis.Client
}

type proxyLatencyRecord struct {
	service.ProxyLatencyInfo
	// Kept for an in-flight metadata-only edit to verify and adopt. Readers
	// see only the current flattened snapshot, even after an endpoint reverts.
	Previous *service.ProxyLatencyInfo `json:"previous_revision,omitempty"`
}

func NewProxyLatencyCache(rdb *redis.Client) service.ProxyLatencyCache {
	return &proxyLatencyCache{rdb: rdb}
}

func (c *proxyLatencyCache) GetProxyLatencies(ctx context.Context, proxyIDs []int64) (map[int64]*service.ProxyLatencyInfo, error) {
	results := make(map[int64]*service.ProxyLatencyInfo)
	if len(proxyIDs) == 0 {
		return results, nil
	}

	keys := make([]string, 0, len(proxyIDs))
	for _, id := range proxyIDs {
		keys = append(keys, proxyLatencyKey(id))
	}

	values, err := c.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return results, err
	}

	for i, raw := range values {
		if raw == nil {
			continue
		}
		var payload []byte
		switch v := raw.(type) {
		case string:
			payload = []byte(v)
		case []byte:
			payload = v
		default:
			continue
		}
		var info service.ProxyLatencyInfo
		if err := json.Unmarshal(payload, &info); err != nil {
			continue
		}
		results[proxyIDs[i]] = &info
	}

	return results, nil
}

func (c *proxyLatencyCache) SetProxyLatency(ctx context.Context, proxyID int64, info *service.ProxyLatencyInfo) error {
	if info == nil {
		return nil
	}
	return c.updateProxyLatency(ctx, proxyID, func(existing *proxyLatencyRecord) (*proxyLatencyRecord, error) {
		record := &proxyLatencyRecord{ProxyLatencyInfo: *info}
		if existing == nil {
			return record, nil
		}
		record.ProxyLatencyInfo = mergeProxyLatencySnapshot(existing.ProxyLatencyInfo, *info)
		if record.ProxyConnectionDigest == existing.ProxyConnectionDigest && record.ProxyConfigUpdatedAt.Equal(existing.ProxyConfigUpdatedAt) {
			record.Previous = existing.Previous
		} else if existing.ProxyConnectionDigest == "" || existing.ProxyConnectionDigest == record.ProxyConnectionDigest {
			record.Previous = &existing.ProxyLatencyInfo
		}
		return record, nil
	})
}

func (c *proxyLatencyCache) AdvanceUnchangedProxyLatency(ctx context.Context, proxyID int64, digest string, previousConfigAt, currentConfigAt time.Time, verifyCurrent func(context.Context) (bool, error)) error {
	return c.updateProxyLatency(ctx, proxyID, func(existing *proxyLatencyRecord) (*proxyLatencyRecord, error) {
		if existing == nil {
			return nil, nil
		}
		alreadyCurrent := existing.ProxyConnectionDigest == digest && existing.ProxyConfigUpdatedAt.Equal(currentConfigAt)
		prior := &existing.ProxyLatencyInfo
		if alreadyCurrent {
			prior = existing.Previous
		}
		if prior == nil {
			return nil, nil
		}
		promoted := *prior
		if promoted.ProxyConnectionDigest == "" {
			if promoted.UpdatedAt.Before(previousConfigAt) || promoted.UpdatedAt.After(currentConfigAt) {
				return nil, nil
			}
			if promoted.QualityObservationTime().Before(previousConfigAt) {
				copyProxyQuality(&promoted, service.ProxyLatencyInfo{})
			}
		} else if promoted.ProxyConnectionDigest != digest || !promoted.ProxyConfigUpdatedAt.Equal(previousConfigAt) {
			return nil, nil
		}
		current, err := verifyCurrent(ctx)
		if err != nil || !current {
			return nil, err
		}
		promoted.ProxyConnectionDigest = digest
		promoted.ProxyConfigUpdatedAt = currentConfigAt
		if alreadyCurrent {
			promoted = mergeProxyLatencySnapshot(promoted, existing.ProxyLatencyInfo)
		}
		return &proxyLatencyRecord{ProxyLatencyInfo: promoted}, nil
	})
}

func (c *proxyLatencyCache) updateProxyLatency(ctx context.Context, proxyID int64, update func(*proxyLatencyRecord) (*proxyLatencyRecord, error)) error {
	key := proxyLatencyKey(proxyID)
	for range 4 {
		err := c.rdb.Watch(ctx, func(tx *redis.Tx) error {
			raw, err := tx.Get(ctx, key).Bytes()
			if err != nil && !errors.Is(err, redis.Nil) {
				return err
			}
			var prior proxyLatencyRecord
			var existing *proxyLatencyRecord
			if err == nil && json.Unmarshal(raw, &prior) == nil {
				existing = &prior
			}
			next, err := update(existing)
			if next == nil || err != nil {
				return err
			}
			payload, err := json.Marshal(next)
			if err != nil {
				return err
			}
			_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				pipe.Set(ctx, key, payload, 0)
				return nil
			})
			return err
		}, key)
		if !errors.Is(err, redis.TxFailedErr) {
			return err
		}
	}
	return redis.TxFailedErr
}

func mergeProxyLatencySnapshot(existing, merged service.ProxyLatencyInfo) service.ProxyLatencyInfo {
	sameConnection := existing.ProxyConnectionDigest == merged.ProxyConnectionDigest
	if sameConnection && merged.ProxyConnectionDigest != "" {
		// Changing an endpoint and changing it back can repeat a digest.
		// A metadata-only edit explicitly advances the old snapshot instead.
		if existing.ProxyConfigUpdatedAt.After(merged.ProxyConfigUpdatedAt) {
			return existing
		}
		if merged.ProxyConfigUpdatedAt.After(existing.ProxyConfigUpdatedAt) {
			return merged
		}
	}
	if !sameConnection {
		if merged.ProxyConnectionDigest == "" || existing.ProxyConfigUpdatedAt.After(merged.ProxyConfigUpdatedAt) {
			return existing
		}
		if existing.ProxyConnectionDigest != "" || existing.UpdatedAt.Before(merged.ProxyConfigUpdatedAt) {
			return merged
		}
	}
	if existing.ProxyConfigUpdatedAt.After(merged.ProxyConfigUpdatedAt) {
		merged.ProxyConfigUpdatedAt = existing.ProxyConfigUpdatedAt
	}
	if existing.UpdatedAt.After(merged.UpdatedAt) {
		merged.Success = existing.Success
		merged.LatencyMs = existing.LatencyMs
		merged.Message = existing.Message
		merged.IPAddress = existing.IPAddress
		merged.Country = existing.Country
		merged.CountryCode = existing.CountryCode
		merged.Region = existing.Region
		merged.City = existing.City
		merged.UpdatedAt = existing.UpdatedAt
	}
	existingQualityAt := existing.QualityObservationTime()
	qualityMatchesConfig := sameConnection || !existingQualityAt.Before(merged.ProxyConfigUpdatedAt)
	if qualityMatchesConfig && (merged.QualityCheckedAt == nil || existingQualityAt.After(merged.QualityObservationTime())) {
		copyProxyQuality(&merged, existing)
	}
	return merged
}

func copyProxyQuality(destination *service.ProxyLatencyInfo, source service.ProxyLatencyInfo) {
	destination.QualityStatus = source.QualityStatus
	destination.QualityScore = source.QualityScore
	destination.QualityGrade = source.QualityGrade
	destination.QualitySummary = source.QualitySummary
	destination.QualityCheckedAt = source.QualityCheckedAt
	destination.QualityObservedAt = source.QualityObservedAt
	destination.QualityCFRay = source.QualityCFRay
}
