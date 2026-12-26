package output

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/fatih/color"
	"github.com/manifoldco/promptui"

	"github.com/mydearniko/speedflare/internal/data"
	"github.com/mydearniko/speedflare/internal/location"
)

var spinner = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func PrintHeader(jsonOutput bool, version string) {
	if jsonOutput {
		return
	}
	cyan := color.New(color.FgCyan)
	cyan.Printf("\n    speedflare v%s\n\n", version)
}

func writeStdout(b []byte) error {
	n, err := os.Stdout.Write(b)
	if err != nil {
		return err
	}
	if n != len(b) {
		return io.ErrShortWrite
	}
	return nil
}

func ShowLocations(client *http.Client, jsonOutput bool) error {
	locs, err := location.FetchLocations(client)
	if err != nil {
		return fmt.Errorf("fetching locations: %w", err)
	}

	slices.SortFunc(locs, func(a, b data.Location) int {
		if a.CCA2 != b.CCA2 {
			return strings.Compare(a.CCA2, b.CCA2)
		}
		return strings.Compare(a.City, b.City)
	})

	if jsonOutput {
		jsonData, err := json.MarshalIndent(locs, "", "  ")
		if err != nil {
			return fmt.Errorf("marshaling locations to JSON: %w", err)
		}
		return writeStdout(append(jsonData, '\n'))
	}

	maxIATA := len("IATA")
	maxCity := len("City")
	maxCountry := len("Country")
	maxRegion := len("Region")
	for _, loc := range locs {
		if len(loc.IATA) > maxIATA {
			maxIATA = len(loc.IATA)
		}
		if len(loc.City) > maxCity {
			maxCity = len(loc.City)
		}
		if len(loc.CCA2) > maxCountry {
			maxCountry = len(loc.CCA2)
		}
		if len(loc.Region) > maxRegion {
			maxRegion = len(loc.Region)
		}
	}

	headerFmt := fmt.Sprintf("%%-%d.%ds %%-%d.%ds %%-%d.%ds %%-%d.%ds\n",
		maxIATA, maxIATA, maxCity, maxCity, maxCountry, maxCountry, maxRegion, maxRegion)
	lineFmt := headerFmt

	var b strings.Builder
	fmt.Fprintf(&b, headerFmt, "IATA", "City", "Country", "Region")
	fmt.Fprintf(&b, "%s %s %s %s\n",
		strings.Repeat("-", maxIATA),
		strings.Repeat("-", maxCity),
		strings.Repeat("-", maxCountry),
		strings.Repeat("-", maxRegion),
	)
	for _, loc := range locs {
		fmt.Fprintf(&b, lineFmt, loc.IATA, loc.City, loc.CCA2, loc.Region)
	}
	return writeStdout([]byte(b.String()))
}

func PrintClientInfo(trace map[string]string, jsonOutput bool, hideIP bool) {
	if jsonOutput {
		return
	}

	ipStr := trace["ip"]
	if hideIP {
		ipStr = "---"
	}

	warpStatus := ""
	if trace["warp"] == "on" {
		if trace["gateway"] == "on" {
			warpStatus = ", Zero Trust WARP"
		} else {
			warpStatus = ", WARP"
		}
	}

	cyan := color.New(color.FgCyan).SprintFunc()
	fmt.Printf("%s Your IP: %s [%s]%s\n", cyan("✓"), ipStr, trace["loc"], warpStatus)
}

func formatServerLine(server data.Server) string {
	name := server.City
	if server.Country != "" {
		if name != "" {
			name += ", "
		}
		name += server.Country
	}

	var line string
	if name != "" {
		line = fmt.Sprintf("Server: %s (%s) [%.4f, %.4f]",
			name, server.IATA, server.Lat, server.Lon)
	} else {
		line = fmt.Sprintf("Server: %s", server.IATA)
	}
	if server.IP != "" {
		line += fmt.Sprintf(" [%s]", server.IP)
	}
	return line
}

func PrintConnectionInfo(trace map[string]string, server data.Server, jsonOutput bool, hideIP bool) {
	if jsonOutput {
		return
	}
	PrintClientInfo(trace, jsonOutput, hideIP)

	if server.IATA != "" {
		cyan := color.New(color.FgCyan).SprintFunc()
		fmt.Printf("%s %s\n\n", cyan("✓"), formatServerLine(server))
	} else {
		fmt.Println()
	}
}

func SelectServer(servers []data.Server) (int, error) {
	cyan := color.New(color.FgCyan).SprintFunc()
	fmt.Printf("%s This network seems to be fragmented, please choose a datacenter:\n", cyan("✓"))

	// 1. Calculate the maximum length of the City name for alignment
	maxCityLen := 0
	for _, s := range servers {
		if len(s.City) > maxCityLen {
			maxCityLen = len(s.City)
		}
	}
	// We want "City," so we add 1 for the comma
	padWidth := maxCityLen + 1

	// 2. Generate dynamic templates with fixed width padding
	// Logic: {{ printf "%s," .City | printf "%-Ns" }} adds the comma, then pads to N width
	activeTpl := fmt.Sprintf(`{{ "▸" | cyan }} {{ if .City }}{{ printf "%%s," .City | printf "%%-%ds" | cyan }} {{ .Country | cyan }} ({{ .IATA | cyan }}){{ else }}{{ .IATA | cyan }}{{ end }}{{ if .HasDistance }} [{{ .Distance | printf "%%.0f" }} km]{{ end }}{{ if .IP }} [{{ .IP | cyan }}]{{ end }}`, padWidth)
	inactiveTpl := fmt.Sprintf(`  {{ if .City }}{{ printf "%%s," .City | printf "%%-%ds" }} {{ .Country }} ({{ .IATA }}){{ else }}{{ .IATA }}{{ end }}{{ if .HasDistance }} [{{ .Distance | printf "%%.0f" }} km]{{ end }}{{ if .IP }} [{{ .IP }}]{{ end }}`, padWidth)

	templates := &promptui.SelectTemplates{
		Label:    "{{ . }}",
		Active:   activeTpl,
		Inactive: inactiveTpl,
	}

	prompt := promptui.Select{
		Label:        "",
		Items:        servers,
		Templates:    templates,
		Size:         10,
		HideHelp:     true,
		Stdout:       os.Stdout,
		HideSelected: true,
	}

	i, _, err := prompt.Run()
	if err != nil {
		if errors.Is(err, promptui.ErrInterrupt) {
			return 0, context.Canceled
		}
		return 0, err
	}

	// Move cursor up one line and clear
	fmt.Print("\033[1A\033[2K\r")

	green := color.New(color.FgGreen).SprintFunc()
	s := servers[i]
	fmt.Printf("%s %s\n", green("✓"), formatServerLine(s))

	return i, nil
}

func OutputJSON(results *data.TestResult) error {
	jsonData, err := json.MarshalIndent(results, "", "  ")
	if err != nil {
		return err
	}
	return writeStdout(append(jsonData, '\n'))
}

func PrintLatencyInfo(stats data.Stats, jsonOutput bool) error {
	if jsonOutput {
		return nil
	}
	green := color.New(color.FgGreen).SprintFunc()
	method := ""
	if stats.Method != "" {
		method = fmt.Sprintf(" [%s]", stats.Method)
	}
	if stats.Failed > 0 {
		method += fmt.Sprintf(" (%d successful, %d failed)", stats.Samples, stats.Failed)
	}
	_, err := fmt.Fprintf(os.Stdout, "%s Latency: %.2f ms (Jitter: %.2f ms, Min: %.2f ms, Max: %.2f ms)%s\n",
		green("✓"),
		stats.Value,
		stats.Jitter,
		stats.Min,
		stats.Max,
		method,
	)
	return err
}

func ProgressReporter(name string, done <-chan struct{}, jsonOutput bool, renderStatus func() string) {
	if jsonOutput {
		return
	}
	cyan := color.New(color.FgCyan).SprintFunc()
	cyanFrames := make([]string, len(spinner))
	for i, s := range spinner {
		cyanFrames[i] = cyan(s)
	}
	i := 0

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-done:
			if i > 0 {
				fmt.Print("\r\033[K")
			}
			return
		case <-ticker.C:
			fmt.Printf("\r\033[K%s %s %s",
				cyanFrames[i%len(cyanFrames)],
				name,
				renderStatus(),
			)
			i++
		}
	}
}

type bidirectionalProgressRenderer struct {
	writer   io.Writer
	rendered bool
}

func (r *bidirectionalProgressRenderer) render(downloadMarker, uploadMarker, downloadStatus, uploadStatus string) {
	if r.rendered {
		fmt.Fprint(r.writer, "\033[1A")
	}

	fmt.Fprintf(r.writer, "\r\033[K%s Download: %s\n", downloadMarker, downloadStatus)
	fmt.Fprintf(r.writer, "\r\033[K%s Upload:   %s", uploadMarker, uploadStatus)
	r.rendered = true
}

func (r *bidirectionalProgressRenderer) clear() {
	if !r.rendered {
		return
	}

	// The cursor is left on the upload row. Clear it, move to the download
	// row, and clear that as well so the final results can replace both rows.
	fmt.Fprint(r.writer, "\r\033[K\033[1A\r\033[K")
	r.rendered = false
}

func BidirectionalProgressReporter(done <-chan struct{}, jsonOutput bool, renderStatus func() (string, string)) {
	if jsonOutput {
		return
	}

	cyan := color.New(color.FgCyan).SprintFunc()
	cyanFrames := make([]string, len(spinner))
	for i, s := range spinner {
		cyanFrames[i] = cyan(s)
	}
	renderer := bidirectionalProgressRenderer{writer: os.Stdout}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	defer renderer.clear()

	for i := 0; ; i++ {
		select {
		case <-done:
			return
		case <-ticker.C:
			downloadStatus, uploadStatus := renderStatus()
			renderer.render(
				cyanFrames[i%len(cyanFrames)],
				cyanFrames[(i+len(cyanFrames)/2)%len(cyanFrames)],
				downloadStatus,
				uploadStatus,
			)
		}
	}
}
