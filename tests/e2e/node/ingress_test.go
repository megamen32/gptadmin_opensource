package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestFence(t *testing.T) {
	entered, finish := make(chan struct{}, 2), make(chan struct{})
	g := &gate{next: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { entered <- struct{}{}; <-finish })}
	call := func() { g.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil)) }
	go call()
	<-entered
	closed := make(chan struct{})
	go func() { g.Lock(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("acknowledged before response")
	case <-time.After(30 * time.Millisecond):
	}
	close(finish)
	<-closed
	go call()
	select {
	case <-entered:
		t.Fatal("forwarded while fenced")
	case <-time.After(30 * time.Millisecond):
	}
	g.Unlock()
	<-entered
}
