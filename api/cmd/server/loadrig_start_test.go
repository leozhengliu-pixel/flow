//go:build loadtest

package main

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestLoadRigTrafficStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wait, start := loadRigTrafficStart(t.Context(), 0)
		sent := make(chan bool, 3)
		for range 3 {
			go func() { sent <- wait() }()
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if len(sent) != 0 {
			t.Fatal("sent before the first sample")
		}
		start()
		for range 3 {
			if !<-sent {
				t.Fatal("missed measured start")
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		blocked, _ := loadRigTrafficStart(ctx, 0)
		go func() { sent <- blocked() }()
		synctest.Wait()
		cancel()
		if <-sent {
			t.Fatal("cancellation started a request")
		}
		warm, measure := loadRigTrafficStart(t.Context(), time.Second)
		if !warm() {
			t.Fatal("explicit warm-up skipped")
		}
		measure()
		if !warm() {
			t.Fatal("traffic disabled during measurement")
		}
	})
}
