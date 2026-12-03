package engine

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// BatchOptions describes a repeat/concurrency test.
type BatchOptions struct {
	Number     string
	Total      int // calls to place in all
	Concurrent int // how many at once
	HoldSecs   int // how long each answered call stays up
}

// BatchProgress is reported after every call start and end.
type BatchProgress struct {
	Total    int
	Started  int
	Finished int
	Answered int
	Failed   int
	Results  map[string]int // result label -> count
	AvgSetup time.Duration  // INVITE to answer, over answered calls
	MaxSetup time.Duration
	AvgMOS   float64 // over calls that received audio
	MinMOS   float64
	NoAudio  int // answered calls that received no RTP at all
	Running  bool
	Elapsed  time.Duration
}

// Summary renders the outcome as a few lines of text.
func (p BatchProgress) Summary() string {
	var b strings.Builder
	state := "finished"
	if p.Running {
		state = "running"
	}
	_, _ = fmt.Fprintf(&b, "%d of %d calls %s in %s\n", p.Finished, p.Total, state, p.Elapsed.Round(100*time.Millisecond))
	_, _ = fmt.Fprintf(&b, "Answered: %d    Failed: %d\n", p.Answered, p.Failed)
	if p.Answered > 0 {
		_, _ = fmt.Fprintf(&b, "Setup time: average %s, slowest %s\n", p.AvgSetup.Round(time.Millisecond), p.MaxSetup.Round(time.Millisecond))
		if p.AvgMOS > 0 {
			_, _ = fmt.Fprintf(&b, "Audio quality (MOS estimate): average %.1f, worst %.1f\n", p.AvgMOS, p.MinMOS)
		}
		if p.NoAudio > 0 {
			_, _ = fmt.Fprintf(&b, "%d answered call(s) received no audio at all\n", p.NoAudio)
		}
	}
	if len(p.Results) > 0 {
		keys := make([]string, 0, len(p.Results))
		for k := range p.Results {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return p.Results[keys[i]] > p.Results[keys[j]] })
		_, _ = b.WriteString("\nOutcomes:\n")
		for _, k := range keys {
			_, _ = fmt.Fprintf(&b, "  %4d ×  %s\n", p.Results[k], k)
		}
	}
	return b.String()
}

// resultLabel groups call results so that durations do not split them.
func resultLabel(result string) string {
	if strings.HasPrefix(result, "Answered") {
		parts := strings.Split(result, " · ")
		return "Answered (" + parts[len(parts)-1] + ")"
	}
	return result
}

// RunBatch places opt.Total calls, opt.Concurrent at a time, without using
// the sound card. onProgress is called from engine goroutines. The returned
// function stops the test and hangs up the calls in flight.
func (e *Engine) RunBatch(p Profile, opt BatchOptions, onProgress func(BatchProgress)) (stop func()) {
	opt.Total = max(opt.Total, 1)
	opt.Concurrent = max(1, min(opt.Concurrent, opt.Total))
	if opt.HoldSecs <= 0 {
		opt.HoldSecs = 5
	}
	var mu sync.Mutex
	prog := BatchProgress{Total: opt.Total, Results: map[string]int{}, Running: true}
	began := time.Now()
	var setupSum time.Duration
	var mosSum float64
	mosN := 0
	live := map[*Call]bool{}
	stopCh := make(chan struct{})
	var once sync.Once

	report := func() {
		prog.Elapsed = time.Since(began)
		cp := prog
		cp.Results = map[string]int{}
		for k, v := range prog.Results {
			cp.Results[k] = v
		}
		if onProgress != nil {
			onProgress(cp)
		}
	}

	go func() {
		sem := make(chan struct{}, opt.Concurrent)
		var wg sync.WaitGroup
	launch:
		for i := 0; i < opt.Total; i++ {
			select {
			case <-stopCh:
				break launch
			case sem <- struct{}{}:
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				c, err := e.CallWith(p, opt.Number, CallOptions{NoDevice: true, NoRecord: true, MaxSecs: opt.HoldSecs})
				mu.Lock()
				prog.Started++
				if err != nil {
					prog.Finished++
					prog.Failed++
					prog.Results["Failed: "+err.Error()]++
					report()
					mu.Unlock()
					return
				}
				live[c] = true
				report()
				mu.Unlock()

				<-c.Done()
				info, st, setup := c.Info(), c.FinalStats(), c.SetupTime()
				mu.Lock()
				delete(live, c)
				prog.Finished++
				prog.Results[resultLabel(info.Status)]++
				if setup > 0 {
					prog.Answered++
					setupSum += setup
					prog.AvgSetup = setupSum / time.Duration(prog.Answered)
					prog.MaxSetup = max(prog.MaxSetup, setup)
					if st.Recv == 0 {
						prog.NoAudio++
					} else if st.MOS > 0 {
						mosSum += st.MOS
						mosN++
						prog.AvgMOS = mosSum / float64(mosN)
						if prog.MinMOS == 0 || st.MOS < prog.MinMOS {
							prog.MinMOS = st.MOS
						}
					}
				} else {
					prog.Failed++
				}
				report()
				mu.Unlock()
			}()
		}
		wg.Wait()
		mu.Lock()
		prog.Running = false
		report()
		mu.Unlock()
	}()

	return func() {
		once.Do(func() {
			close(stopCh)
			mu.Lock()
			calls := make([]*Call, 0, len(live))
			for c := range live {
				calls = append(calls, c)
			}
			mu.Unlock()
			for _, c := range calls {
				c.Hangup()
			}
		})
	}
}
