package service

import (
	"os"
	"time"
)

// Probe and emergency traffic use separate ledgers. Their respective file
// locks protect read-modify-write across processes sharing the same volume.
type imageDaySpend struct {
	Day    string
	Calls  int
	Micros int64
}

func imageBudgetDay(now time.Time) string {
	return now.In(time.FixedZone("CST", 8*3600)).Format("2006-01-02")
}

func readImageSpend(path string, now time.Time, callsCap int, moneyCap int64) (imageDaySpend, bool) {
	day := imageBudgetDay(now)
	var spent imageDaySpend
	data, err := os.ReadFile(path)
	if err == nil {
		if decodeImageSettings(string(data), &spent) != nil || spent.Day > day || spent.Calls < 1 || spent.Calls > callsCap || spent.Micros <= 0 || spent.Micros > moneyCap {
			return imageDaySpend{}, false
		}
		if _, err = time.Parse("2006-01-02", spent.Day); err != nil {
			return imageDaySpend{}, false
		}
	} else if !os.IsNotExist(err) {
		return imageDaySpend{}, false
	}
	if spent.Day != day {
		spent = imageDaySpend{Day: day}
	}
	return spent, true
}

func reserveImageSpend(path string, now time.Time, cost int64, limit int, budget int64, callsCap int, moneyCap int64) bool {
	spent, ok := readImageSpend(path, now, callsCap, moneyCap)
	if !ok || cost <= 0 || limit > callsCap || budget > moneyCap || spent.Calls >= limit || cost > budget-spent.Micros {
		return false
	}
	spent.Calls++
	spent.Micros += cost
	return writeImageRecord(path, spent) == nil
}
