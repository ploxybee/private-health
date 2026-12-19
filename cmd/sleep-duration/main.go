// Command sleep-duration displays daily sleep duration from a health-fetch export.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"
)

const dateLayout = "2006-01-02"

type export struct {
	StartDate        string                       `json:"start_date"`
	EndDateExclusive string                       `json:"end_date_exclusive"`
	Records          map[string][]json.RawMessage `json:"records"`
}

type sleepPage struct {
	DataPoints []struct {
		Sleep struct {
			Interval struct {
				EndTime      string `json:"endTime"`
				EndUTCOffset string `json:"endUtcOffset"`
			} `json:"interval"`
			Summary struct {
				MinutesAsleep string `json:"minutesAsleep"`
			} `json:"summary"`
		} `json:"sleep"`
	} `json:"dataPoints"`
}

func main() {
	input := flag.String("input", "private/health-data.json", "health-fetch JSON export")
	flag.Parse()
	if err := display(*input, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

func display(path string, out io.Writer) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open export: %w", err)
	}
	defer file.Close()
	var data export
	if err := json.NewDecoder(file).Decode(&data); err != nil {
		return fmt.Errorf("parse export: %w", err)
	}
	start, err := time.Parse(dateLayout, data.StartDate)
	if err != nil {
		return fmt.Errorf("invalid start date: %w", err)
	}
	end, err := time.Parse(dateLayout, data.EndDateExclusive)
	if err != nil || !end.After(start) {
		return fmt.Errorf("invalid exclusive end date")
	}
	pages, ok := data.Records["sleep"]
	if !ok || pages == nil {
		return fmt.Errorf("export has no sleep records")
	}
	totals := make(map[string]int64)
	for i, raw := range pages {
		var page sleepPage
		if err := json.Unmarshal(raw, &page); err != nil {
			return fmt.Errorf("parse sleep page %d: %w", i+1, err)
		}
		for j, point := range page.DataPoints {
			interval := point.Sleep.Interval
			endTime, err := time.Parse(time.RFC3339Nano, interval.EndTime)
			if err != nil {
				return fmt.Errorf("sleep page %d session %d: invalid end time", i+1, j+1)
			}
			offset, err := time.ParseDuration(interval.EndUTCOffset)
			if err != nil || offset < -24*time.Hour || offset > 24*time.Hour {
				return fmt.Errorf("sleep page %d session %d: invalid end UTC offset", i+1, j+1)
			}
			minutes, err := strconv.ParseInt(point.Sleep.Summary.MinutesAsleep, 10, 64)
			if err != nil || minutes < 0 {
				return fmt.Errorf("sleep page %d session %d: invalid minutes asleep", i+1, j+1)
			}
			date := endTime.UTC().Add(offset).Format(dateLayout)
			if date < data.StartDate || date >= data.EndDateExclusive {
				return fmt.Errorf("sleep page %d session %d: end date outside export range", i+1, j+1)
			}
			totals[date] += minutes
		}
	}
	if _, err := fmt.Fprintln(out, "Date        Sleep duration"); err != nil {
		return err
	}
	for day := start; day.Before(end); day = day.AddDate(0, 0, 1) {
		date := day.Format(dateLayout)
		minutes, ok := totals[date]
		if !ok {
			_, err = fmt.Fprintf(out, "%s  no data\n", date)
		} else {
			_, err = fmt.Fprintf(out, "%s  %dh %02dm\n", date, minutes/60, minutes%60)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
