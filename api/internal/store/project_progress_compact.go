package store

import (
	"slices"
	"time"

	"flow/api/internal/domain"
)

const (
	progressMonthlyBuckets   = 54
	maxCompactProgressPoints = 162
)

// compactProgressDates keeps the original weekly grid in the recent window.
// An older bucket keeps its last weekly sample. The original first sample
// anchors the weekly grid and the original last sample records its coverage.
func compactProgressDates(start, end time.Time) []time.Time {
	cutoff := end.AddDate(-2, 0, 0)
	dates := make([]time.Time, 1, maxCompactProgressPoints)
	dates[0] = start
	const week = 7 * 86400
	month := time.Date(cutoff.Year(), cutoff.Month(), 1, 0, 0, 0, 0, time.UTC)
	for offset := 1 - progressMonthlyBuckets; offset <= 0; offset++ {
		first := month.AddDate(0, offset, 0)
		until := first.AddDate(0, 1, 0)
		if cutoff.Before(until) {
			until = cutoff
		}
		seconds := until.Unix() - start.Unix() - 1
		if seconds < 0 {
			continue
		}
		date := time.Unix(start.Unix()+seconds/week*week, 0).UTC()
		if !date.Before(first) && date.After(start) {
			dates = append(dates, date)
		}
	}
	weeks := max(1, (cutoff.Unix()-start.Unix()+week-1)/week)
	for date := time.Unix(start.Unix()+weeks*week, 0).UTC(); !date.After(end); date = date.AddDate(0, 0, 7) {
		dates = append(dates, date)
	}
	if !dates[len(dates)-1].Equal(end) {
		dates = append(dates, end)
	}
	return dates
}

func sameProgressTotals(a, b domain.ProjectProgressHistoryPoint) bool {
	a.Date, b.Date = time.Time{}, time.Time{}
	return a == b
}

// Store the first sample of each run plus the final sample. The reader
// restores intermediate dates before the chart interpolates or forecasts.
func storeCompactProgress(project *domain.Project, grid []time.Time, at func(time.Time) domain.ProjectProgressHistoryPoint) bool {
	points := make([]domain.ProjectProgressHistoryPoint, 0, min(len(grid), 8))
	for i, date := range grid {
		point := at(date)
		point.Date = date
		if i == 0 || i == len(grid)-1 || !sameProgressTotals(points[len(points)-1], point) {
			points = append(points, point)
		}
	}
	if project.ProgressHistoryCompact && slices.Equal(points, project.ProgressHistory) {
		return false
	}
	clearProjectProgressHistories(project)
	project.ProgressHistory, project.ProgressHistoryCompact = points, true
	return true
}

func progressSampleAt(points []domain.ProjectProgressHistoryPoint, date time.Time) domain.ProjectProgressHistoryPoint {
	index, exact := slices.BinarySearchFunc(points, date, func(point domain.ProjectProgressHistoryPoint, date time.Time) int {
		return point.Date.Compare(date)
	})
	if !exact && index > 0 {
		index--
	}
	return points[index]
}

func compactStoredProgress(project *domain.Project) bool {
	points := project.ProgressHistory
	if len(points) == 0 || project.ProgressHistoryCompact {
		return false
	}
	grid := compactProgressDates(points[0].Date, points[len(points)-1].Date)
	return storeCompactProgress(project, grid, func(date time.Time) domain.ProjectProgressHistoryPoint {
		return progressSampleAt(points, date)
	})
}

// unpackStoredProgress restores the weekly wire shape for older writers.
// Weeks discarded by retention are filled with the preceding retained sample.
func unpackStoredProgress(project *domain.Project) bool {
	points := project.ProgressHistory
	if len(points) == 0 || !project.ProgressHistoryCompact {
		return false
	}
	var series progressSeries
	for _, date := range weeklyProgressDates(points[0].Date, points[len(points)-1].Date) {
		point := progressSampleAt(points, date)
		point.Date = date
		series.appendPoint(point)
	}
	return series.store(project)
}
