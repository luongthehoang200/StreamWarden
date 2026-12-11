// Command loadgen sends a known mix of events, some of them twice, then checks in
// Postgres that each one had exactly the effect it should have had.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/luongthehoang200/streamwarden/internal/event"
)

func main() {
	var c config
	flag.StringVar(&c.url, "url", "http://127.0.0.1:8080", "API address")
	flag.StringVar(&c.token, "token", "service-token", "service token")
	flag.StringVar(&c.db, "db", "", "Postgres URL, for checking the results")
	flag.IntVar(&c.events, "events", 100_000, "distinct events to send")
	flag.IntVar(&c.batch, "batch", 100, "events per request")
	flag.IntVar(&c.clients, "clients", 8, "concurrent senders")
	flag.IntVar(&c.rate, "rate", 0, "events per second; 0 means as fast as possible")
	flag.Parse()
	if c.db == "" || c.events < 1 || c.batch < 1 || c.batch > 500 || c.clients < 1 || c.rate < 0 {
		log.Fatal("-db is required, -batch must be 1-500, and the other numbers must be positive")
	}
	if err := run(context.Background(), c); err != nil {
		log.Fatal("FAILED: ", err)
	}
}

type config struct {
	url, token, db               string
	events, batch, clients, rate int
}

func run(ctx context.Context, c config) error {
	db, err := pgx.Connect(ctx, c.db)
	if err != nil {
		return err
	}
	defer db.Close(ctx)

	// Ids are unique per run, so runs can share a database.
	runID := strconv.FormatInt(time.Now().UnixNano(), 36)
	var batches [][]event.Event
	var cur []event.Event
	wantStrikes, wantCases, sent := 0, 0, 0
	for i := range c.events {
		e := event.Event{
			ID: fmt.Sprintf("%s-%d", runID, i), Type: event.Comment,
			RoomID: fmt.Sprintf("%s-room-%d", runID, i%500), UserID: fmt.Sprintf("%s-user-%d", runID, i),
			Text: fmt.Sprintf("hello from viewer %d, love the stream", i),
		}
		switch {
		case i%100 < 3:
			e.Text = "get fr33 c0ins on my page"
			wantStrikes++
		case i%100 < 5:
			e.Text = "nobody likes you"
			wantCases++
		}
		cur = append(cur, e)
		if i%21 == 0 { // a producer retrying after a timeout
			cur = append(cur, e)
		}
		if len(cur) >= c.batch-1 || i == c.events-1 {
			batches = append(batches, cur)
			sent += len(cur)
			cur = nil
		}
	}

	work := make(chan []event.Event)
	latencies := make([][]time.Duration, c.clients)
	var shed atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan error, c.clients)
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: c.clients}}
	start := time.Now()
	for i := range c.clients {
		wg.Go(func() {
			var failed error
			for b := range work { // keep draining after a failure, so the feeder never blocks
				if failed != nil {
					continue
				}
				var took time.Duration
				if took, failed = send(client, c, b, &shed); failed != nil {
					errs <- failed
					continue
				}
				latencies[i] = append(latencies[i], took)
			}
		})
	}
	queued := 0
	for _, b := range batches {
		if c.rate > 0 {
			due := start.Add(time.Duration(float64(queued) / float64(c.rate) * float64(time.Second)))
			time.Sleep(time.Until(due))
		}
		work <- b
		queued += len(b)
	}
	close(work)
	wg.Wait()
	select {
	case err := <-errs:
		return err
	default:
	}
	sendTime := time.Since(start)

	if err := waitDrained(client, c.url); err != nil {
		return err
	}
	total := time.Since(start)

	all := slices.Concat(latencies...)
	slices.Sort(all)
	fmt.Printf("sent        %d messages (%d distinct events) in %.1fs = %.0f/s\n", sent, c.events, sendTime.Seconds(), float64(sent)/sendTime.Seconds())
	fmt.Printf("processed   everything after %.1fs = %.0f/s\n", total.Seconds(), float64(sent)/total.Seconds())
	fmt.Printf("ingest      p50 %v  p99 %v per request of ~%d events, %d shed and retried\n",
		pct(all, .50), pct(all, .99), c.batch, shed.Load())

	var p50, p99 float64
	var strikes, struckUsers, cases int
	err = db.QueryRow(ctx, `
		SELECT percentile_cont(0.50) WITHIN GROUP (ORDER BY extract(epoch FROM decided_at - received_at) * 1000),
		       percentile_cont(0.99) WITHIN GROUP (ORDER BY extract(epoch FROM decided_at - received_at) * 1000)
		FROM decisions WHERE event_id LIKE $1 || '-%'`, runID).Scan(&p50, &p99)
	if err != nil {
		return err
	}
	fmt.Printf("decision    p50 %.0fms  p99 %.0fms from ingestion to commit (flagged events)\n", p50, p99)
	err = db.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM strikes WHERE user_id LIKE $1 || '-%'),
		       (SELECT count(DISTINCT user_id) FROM strikes WHERE user_id LIKE $1 || '-%'),
		       (SELECT coalesce(sum(hits), 0) FROM cases WHERE user_id LIKE $1 || '-%')`, runID).Scan(&strikes, &struckUsers, &cases)
	if err != nil {
		return err
	}
	fmt.Printf("strikes     %d (want %d)\nreview hits %d (want %d)\n", strikes, wantStrikes, cases, wantCases)
	if strikes != wantStrikes || struckUsers != wantStrikes || cases != wantCases {
		return errors.New("effects do not match the events sent")
	}
	fmt.Println("OK: no event lost, none applied twice")
	return nil
}

// send delivers one batch, backing off while the API sheds load.
func send(client *http.Client, c config, b []event.Event, shed *atomic.Int64) (time.Duration, error) {
	body, err := json.Marshal(map[string]any{"events": b})
	if err != nil {
		return 0, err
	}
	for range 120 {
		req, err := http.NewRequest(http.MethodPost, c.url+"/v1/events", bytes.NewReader(body))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		start := time.Now()
		res, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		msg, _ := io.ReadAll(res.Body)
		res.Body.Close()
		switch res.StatusCode {
		case http.StatusAccepted:
			return time.Since(start), nil
		case http.StatusServiceUnavailable:
			shed.Add(1)
			time.Sleep(time.Second)
		default:
			return 0, fmt.Errorf("ingest: %s: %s", res.Status, msg)
		}
	}
	return 0, errors.New("API kept shedding load for two minutes")
}

// waitDrained watches the backlog gauge, which the API samples every 100ms.
func waitDrained(client *http.Client, url string) error {
	time.Sleep(250 * time.Millisecond)
	for end := time.Now().Add(5 * time.Minute); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		res, err := client.Get(url + "/metrics")
		if err != nil {
			return err
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			return err
		}
		if bytes.Contains(body, []byte("\nstreamwarden_queue_backlog 0\n")) {
			return nil
		}
	}
	return errors.New("the backlog never drained")
}

func pct(sorted []time.Duration, p float64) time.Duration {
	return sorted[int(p*float64(len(sorted)-1))].Round(10 * time.Microsecond)
}
