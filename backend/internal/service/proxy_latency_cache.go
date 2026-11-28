package service

import (
	"context"
	"time"
)

type ProxyLatencyInfo struct {
	Success               bool       `json:"success"`
	LatencyMs             *int64     `json:"latency_ms,omitempty"`
	Message               string     `json:"message,omitempty"`
	IPAddress             string     `json:"ip_address,omitempty"`
	Country               string     `json:"country,omitempty"`
	CountryCode           string     `json:"country_code,omitempty"`
	Region                string     `json:"region,omitempty"`
	City                  string     `json:"city,omitempty"`
	QualityStatus         string     `json:"quality_status,omitempty"`
	QualityScore          *int       `json:"quality_score,omitempty"`
	QualityGrade          string     `json:"quality_grade,omitempty"`
	QualitySummary        string     `json:"quality_summary,omitempty"`
	QualityCheckedAt      *int64     `json:"quality_checked_at,omitempty"`
	QualityObservedAt     *time.Time `json:"quality_observed_at,omitempty"`
	QualityCFRay          string     `json:"quality_cf_ray,omitempty"`
	UpdatedAt             time.Time  `json:"updated_at"`
	ProxyConnectionDigest string     `json:"proxy_connection_digest,omitempty"`
	ProxyConfigUpdatedAt  time.Time  `json:"proxy_config_updated_at,omitzero"`
}

// QualityObservationTime also handles snapshots saved with only second precision.
func (info ProxyLatencyInfo) QualityObservationTime() time.Time {
	if info.QualityObservedAt != nil {
		return *info.QualityObservedAt
	}
	if info.QualityCheckedAt != nil {
		return time.Unix(*info.QualityCheckedAt, 0)
	}
	return time.Time{}
}

type ProxyLatencyCache interface {
	GetProxyLatencies(ctx context.Context, proxyIDs []int64) (map[int64]*ProxyLatencyInfo, error)
	SetProxyLatency(ctx context.Context, proxyID int64, info *ProxyLatencyInfo) error
	AdvanceUnchangedProxyLatency(ctx context.Context, proxyID int64, digest string, previousConfigAt, currentConfigAt time.Time, verifyCurrent func(context.Context) (bool, error)) error
}
