package billing

import (
	"database/sql"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

// Run with -run '^$' -bench '^BenchmarkConcurrentBilling$' -benchtime=1024x -count=3.
// Each client has a distinct key and starts its next call after settlement.
// Timing includes both commits, lock waits and authentication, with no
// inference delay, HTTP traffic or database setup.
func BenchmarkConcurrentBilling(b *testing.B) {
	for _, clients := range []int{1, 4, 16, 64} {
		for _, orgs := range slices.Compact([]int{1, clients}) {
			b.Run(fmt.Sprintf("clients=%d/orgs=%d", clients, orgs), func(b *testing.B) {
				secrets := benchClients(b, clients, orgs)
				samples := make([]time.Duration, b.N)
				errs := make([]error, b.N)
				start := make(chan struct{})
				var ready, done sync.WaitGroup
				ready.Add(clients)
				for i, secret := range secrets {
					done.Go(func() {
						ready.Done()
						<-start
						for n := i; n < b.N; n += clients {
							begin := time.Now()
							errs[n] = benchCall(secret)
							samples[n] = time.Since(begin)
						}
					})
				}
				ready.Wait()
				b.ResetTimer()
				close(start)
				done.Wait()
				b.StopTimer()

				failures := 0
				var first error
				for _, err := range errs {
					if err != nil {
						failures++
						if first == nil {
							first = err
						}
					}
				}
				slices.Sort(samples)
				b.ReportMetric(float64(samples[(b.N-1)/2])/float64(time.Millisecond), "p50-ms")
				b.ReportMetric(float64(samples[(95*b.N-1)/100])/float64(time.Millisecond), "p95-ms")
				b.ReportMetric(float64(b.N-failures)/b.Elapsed().Seconds(), "calls/s")
				b.ReportMetric(float64(failures), "errors")
				if first != nil {
					b.Fatalf("%d/%d calls failed, first error: %v", failures, b.N, first)
				}
				s := overview(b)
				var calls int64
				for _, o := range s.Orgs {
					calls += o.Calls
				}
				if calls != benchHistory+int64(b.N) || len(s.Holds) != 0 {
					b.Fatalf("posted %d calls, %d open holds", calls, len(s.Holds))
				}
			})
		}
	}
}

const benchHistory = 16_384

// Populate all indexes from real posted charges, with matching lifetime
// totals. Hold the number of historical calls fixed across client counts.
func benchClients(b *testing.B, clients, orgs int) []string {
	home(b)
	check(b, SetPrice(Price{Model: "acme/chat", Input: "2", Output: "8", Factor: "1.25"}))
	secrets := make([]string, clients)
	ids := make([]string, orgs)
	for i := range orgs {
		name := fmt.Sprintf("team-%d", i)
		o, err := CreateOrg(name, "0.8")
		check(b, err)
		check(b, Credit(o.ID, "1000000", name, "prepaid"))
		ids[i] = o.ID
	}
	for i := range clients {
		_, secret, err := IssueKey(ids[i%orgs], fmt.Sprintf("client-%d", i))
		check(b, err)
		secrets[i] = secret
		check(b, benchCall(secret))
	}
	check(b, transact(write, func(tx *sql.Tx) error {
		perKey := benchHistory / clients
		_, err := tx.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?)
			INSERT INTO ledger (id,at,org_id,key_id,kind,amount,model,input,output,input_rate,output_rate,model_factor,org_factor)
			SELECT 'tx_'||lower(hex(randomblob(16))),at-i*1000000,org_id,key_id,kind,amount,model,input,output,input_rate,output_rate,model_factor,org_factor
			FROM ledger CROSS JOIN n WHERE kind='charge'`, perKey-1)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE keys SET input=input*?, output=output*?, calls=calls*?, spent=spent*?", perKey, perKey, perKey, perKey); err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE orgs SET spent=spent*?", perKey)
		return err
	}))
	return secrets
}

func benchCall(secret string) error {
	k, err := Authenticate(secret)
	if err != nil {
		return fmt.Errorf("authenticate: %w", err)
	}
	id, err := Reserve(k.ID, "acme/chat", 8192, 4096)
	if err != nil {
		return fmt.Errorf("reserve: %w", err)
	}
	if err := Settle(id, 2048, 512); err != nil {
		return fmt.Errorf("settle: %w", err)
	}
	return nil
}
