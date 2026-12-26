package data

import "time"

type Location struct {
	IATA   string  `json:"iata"`
	City   string  `json:"city"`
	CCA2   string  `json:"cca2"`
	Region string  `json:"region"`
	Lat    float64 `json:"lat"`
	Lon    float64 `json:"lon"`
}

type TestResult struct {
	IP       string `json:"ip"`
	Server   Server `json:"server"`
	Latency  Stats  `json:"latency"`
	Download Speed  `json:"download"`
	Upload   Speed  `json:"upload"`
}

type Server struct {
	IATA        string  `json:"iata"`
	City        string  `json:"city"`
	Country     string  `json:"country"`
	Lat         float64 `json:"lat"`
	Lon         float64 `json:"lon"`
	IP          string  `json:"ip,omitempty"`       // The Anycast IP used
	Distance    float64 `json:"distance,omitempty"` // Distance from the estimated user location in km
	HasDistance bool    `json:"-"`                  // Whether Distance is based on a user-location estimate
}

type Stats struct {
	Value   float64  `json:"value_ms"`
	Jitter  float64  `json:"jitter_ms"`
	Min     float64  `json:"min_ms"`
	Max     float64  `json:"max_ms"`
	Method  string   `json:"method,omitempty"`
	Samples int      `json:"samples,omitempty"`
	Failed  int      `json:"failed,omitempty"`
	DeltaMS *float64 `json:"delta_ms,omitempty"`
}

type Speed struct {
	Mbps          float64   `json:"mbps"`
	DataMB        float64   `json:"data_mb"`
	Start         time.Time `json:"-"`
	End           time.Time `json:"-"`
	DurationMS    float64   `json:"duration_ms,omitempty"`
	MeasuredBytes int64     `json:"measured_bytes,omitempty"`
	Quality       string    `json:"quality,omitempty"` // ok, partial, interrupted, unstable, limited, insufficient
	Warnings      []string  `json:"warnings,omitempty"`
	LoadedLatency *Stats    `json:"loaded_latency,omitempty"`
	Samples       int       `json:"samples,omitempty"`
	CV            float64   `json:"cv,omitempty"`
	Failures      int       `json:"failures,omitempty"`
	Retries       int       `json:"retries,omitempty"`
	CPUCores      float64   `json:"cpu_cores,omitempty"` // average CPU cores consumed per wall second
}
