package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProvisionalPipeRequiresLiveParentAndVerifiedIssuer(t *testing.T) {
	for _, value := range []string{"", "INVALID\n"} {
		if awaitProvisional(context.Background(), strings.NewReader(value), io.Discard, time.Second, func(context.Context) error { return nil }, nil) {
			t.Fatal("invalid or closed pipe confirmed")
		}
	}
	reader, writer := io.Pipe()
	result := make(chan bool, 1)
	go func() {
		result <- awaitProvisional(context.Background(), reader, io.Discard, time.Second, func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }, nil)
	}()
	if _, err := io.WriteString(writer, "CONFIRM\n"); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	if <-result {
		t.Fatal("parent disappearance during verification confirmed")
	}
	reader, writer = io.Pipe()
	go func() {
		result <- awaitProvisional(context.Background(), reader, io.Discard, time.Second, func(context.Context) error { return errors.New("mismatch") }, nil)
	}()
	if _, err := io.WriteString(writer, "CONFIRM\n"); err != nil {
		t.Fatal(err)
	}
	if <-result {
		t.Fatal("issuer mismatch confirmed")
	}
	writer.Close()
	reader, writer = io.Pipe()
	var output bytes.Buffer
	go func() {
		result <- awaitProvisional(context.Background(), reader, &output, time.Second, func(context.Context) error { return nil }, nil)
	}()
	if _, err := io.WriteString(writer, "CONFIRM\n"); err != nil {
		t.Fatal(err)
	}
	if !<-result || output.String() != "READER_CONFIRMED\n" {
		t.Fatal("verified explicit confirmation failed")
	}
	writer.Close()
	reader.Close()
	reader, writer = io.Pipe()
	if awaitProvisional(context.Background(), reader, io.Discard, 20*time.Millisecond, func(context.Context) error { return nil }, nil) {
		t.Fatal("unconfirmed timeout accepted")
	}
	writer.Close()
	reader.Close()
	reader, writer = io.Pipe()
	ackReader, ackWriter := io.Pipe()
	ackReader.Close()
	go func() {
		result <- awaitProvisional(context.Background(), reader, ackWriter, time.Second, func(context.Context) error { return nil }, nil)
	}()
	if _, err := io.WriteString(writer, "CONFIRM\n"); err != nil {
		t.Fatal(err)
	}
	if <-result {
		t.Fatal("confirmation survived a failed acknowledgement")
	}
	writer.Close()
	reader.Close()
	ackWriter.Close()
}

func TestProvisionalMarkerRollbackOnFailedAcknowledgement(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "confirmed")
	reader, writer := io.Pipe()
	ackReader, ackWriter := io.Pipe()
	ackReader.Close()
	result := make(chan bool, 1)
	go func() {
		result <- awaitProvisional(context.Background(), reader, ackWriter, time.Second,
			func(context.Context) error { return nil }, func() (func(), error) { return commitProvisionalMarker(marker) })
	}()
	if _, err := io.WriteString(writer, "CONFIRM\n"); err != nil {
		t.Fatal(err)
	}
	if <-result {
		t.Fatal("failed acknowledgement was accepted")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("marker was not rolled back: %v", err)
	}
	writer.Close()
	reader.Close()
	ackWriter.Close()
}
