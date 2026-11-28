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
	key := proxyLatencyKey(proxyID)
	for range 4 {
		err := c.rdb.Watch(ctx, func(tx *redis.Tx) error {
			merged := *info
			raw, err := tx.Get(ctx, key).Bytes()
			if err != nil && !errors.Is(err, redis.Nil) {
				return err
			}
			var existing service.ProxyLatencyInfo
			if err == nil && json.Unmarshal(raw, &existing) == nil {
				merged = mergeProxyLatencySnapshot(existing, merged)
			}
			payload, err := json.Marshal(merged)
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
	if existing.ProxyConnectionDigest != merged.ProxyConnectionDigest {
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
	if merged.QualityCheckedAt == nil || proxyQualityObservationTime(existing).After(proxyQualityObservationTime(merged)) {
		merged.QualityStatus = existing.QualityStatus
		merged.QualityScore = existing.QualityScore
		merged.QualityGrade = existing.QualityGrade
		merged.QualitySummary = existing.QualitySummary
		merged.QualityCheckedAt = existing.QualityCheckedAt
		merged.QualityObservedAt = existing.QualityObservedAt
		merged.QualityCFRay = existing.QualityCFRay
	}
	return merged
}

func proxyQualityObservationTime(info service.ProxyLatencyInfo) time.Time {
	if info.QualityObservedAt != nil {
		return *info.QualityObservedAt
	}
	if info.QualityCheckedAt != nil {
		return time.Unix(*info.QualityCheckedAt, 0)
	}
	return time.Time{}
}
