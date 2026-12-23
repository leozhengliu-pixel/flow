package store

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
)

var slotGoroutines = struct {
	sync.Mutex
	open map[string]map[*writeSlot]string
	seen map[string]bool
}{open: map[string]map[*writeSlot]string{}, seen: map[string]bool{}}

func goroutineAndCallers() (string, string, bool) {
	raw := make([]byte, 64)
	raw = raw[:runtime.Stack(raw, false)]
	id := string(bytes.Fields(raw)[1])
	pcs := make([]uintptr, 40)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs)])
	var names []string
	fromTest := false
	for {
		frame, more := frames.Next()
		name := frame.Function[strings.LastIndex(frame.Function, "/")+1:]
		if !strings.Contains(name, "writeSlots") && !strings.Contains(name, "riteSlot(") && !strings.Contains(name, "takeWriteSlot") && !strings.Contains(name, "reserveWriteSlot") &&
			!strings.HasSuffix(name, ").BeginTx") && !strings.HasSuffix(name, ").beginTxOn") && !strings.HasSuffix(name, "sqlDatabase).ExecContext") && !strings.Contains(name, "coldWriteMutex") {
			if len(names) == 0 {
				fromTest = strings.HasSuffix(frame.File, "_test.go")
			}
			names = append(names, fmt.Sprintf("%s:%d", name, frame.Line))
		}
		if !more || len(names) == 9 {
			break
		}
	}
	return id, strings.Join(names, " < "), fromTest
}

func NestedSlotsForTesting() int {
	slotGoroutines.Lock()
	defer slotGoroutines.Unlock()
	return len(slotGoroutines.seen)
}

// ListNestedSlotsForTesting repeats every hit at the end of the log.
func ListNestedSlotsForTesting() {
	slotGoroutines.Lock()
	defer slotGoroutines.Unlock()
	for line := range slotGoroutines.seen {
		fmt.Fprintln(os.Stderr, strings.Replace(line, "NESTED-SLOT", "NESTED-END", 1))
	}
}

func noteNestedSlot(what string) (string, string, bool) {
	id, at, fromTest := goroutineAndCallers()
	slotGoroutines.Lock()
	defer slotGoroutines.Unlock()
	if !fromTest {
		for _, outer := range slotGoroutines.open[id] {
			line := "    nested_test.go:1: NESTED-SLOT " + what + " | " + at + " | INSIDE " + outer
			if !slotGoroutines.seen[line] {
				slotGoroutines.seen[line] = true
				fmt.Fprintln(os.Stderr, line)
			}
		}
	}
	return id, at, fromTest
}

func noteSlotTaken(slot *writeSlot, id, at string, fromTest bool) {
	if fromTest {
		return
	}
	slotGoroutines.Lock()
	defer slotGoroutines.Unlock()
	slot.goroutine = id
	if slotGoroutines.open[id] == nil {
		slotGoroutines.open[id] = map[*writeSlot]string{}
	}
	slotGoroutines.open[id][slot] = at
}

func noteSlotReleased(slot *writeSlot) {
	slotGoroutines.Lock()
	defer slotGoroutines.Unlock()
	delete(slotGoroutines.open[slot.goroutine], slot)
	if len(slotGoroutines.open[slot.goroutine]) == 0 {
		delete(slotGoroutines.open, slot.goroutine)
	}
}

// plantNestedLock is not in a test file, so the detector must report it.
func plantNestedLock() {
	slot := &writeSlot{}
	id, at, _ := goroutineAndCallers()
	noteSlotTaken(slot, id, "planted by "+at, false)
	defer noteSlotReleased(slot)
	var lock coldWriteMutex
	lock.Lock()
	lock.Unlock()
}
