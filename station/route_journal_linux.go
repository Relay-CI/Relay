package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"golang.org/x/sys/unix"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
)

// The bootstrap file identifies one listener lifetime. Each generation
// overwrites only the older of two separate, page-aligned slots. No rename
// or directory flush is needed after bootstrap. A torn write fails the CRC.
// Writers hold lockProxy through acknowledgement. Readers tolerate a writer
// by validating both slots and choosing the newest complete record.
const routeSlotSize = 16 << 10

func journalPath(rec *SlotRecord) string {
	return filepath.Join(proxyDir(rec.App), "routes-"+rec.Journal)
}

func writeRoute(f *os.File, rec *SlotRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if len(data) > routeSlotSize-8 {
		return fmt.Errorf("proxy record exceeds %d bytes", routeSlotSize-8)
	}
	var page [routeSlotSize]byte
	binary.LittleEndian.PutUint32(page[:4], uint32(len(data)))
	binary.LittleEndian.PutUint32(page[4:8], crc32.ChecksumIEEE(data))
	copy(page[8:], data)
	// Write only the blocks the record needs. The length and checksum exclude
	// whatever an earlier, longer record left behind them.
	used := (8 + len(data) + 4095) &^ 4095
	offset := int64(rec.Generation%2) * routeSlotSize
	if _, err = f.WriteAt(page[:used], offset); err == nil {
		err = routeSync(f)
	}
	if err != nil {
		// The record may be readable from the page cache without being durable.
		// Clear it, so that every reader keeps the previous generation.
		var blank [8]byte
		_, _ = f.WriteAt(blank[:], offset)
		_ = routeSync(f)
	}
	return err
}

// routeSync is a variable so tests can make the disk fail.
var routeSync = func(f *os.File) error { return unix.Fdatasync(int(f.Fd())) }

// removeStaleJournals deletes journals of earlier listeners of the same app.
func removeStaleJournals(rec *SlotRecord) {
	paths, _ := filepath.Glob(filepath.Join(proxyDir(rec.App), "routes-*"))
	for _, p := range paths {
		if p != journalPath(rec) {
			_ = os.Remove(p)
		}
	}
}

func initializeJournal(rec *SlotRecord) error {
	rec.Journal = randHex(12)
	f, err := os.OpenFile(journalPath(rec), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	// Allocate both slots now: later generations never need new blocks, so they
	// cannot run out of space or wait for a filesystem metadata commit.
	if _, err = f.Write(make([]byte, 2*routeSlotSize)); err == nil {
		err = routeSync(f)
	}
	if err == nil {
		err = writeRoute(f, rec)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

func saveRouteSwap(rec *SlotRecord) error {
	if rec.Journal == "" {
		return saveSlotRecord(rec)
	}
	f, err := os.OpenFile(journalPath(rec), os.O_WRONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if rec.Generation == ^uint64(0) {
		return fmt.Errorf("route generation exhausted")
	}
	rec.Generation++
	if err = writeRoute(f, normalizeSlotRecord(rec)); err != nil {
		rec.Generation--
	}
	return err
}

func readJournal(base *SlotRecord) *SlotRecord {
	if len(base.Journal) != 24 || !validProxyApp(base.Journal) {
		return nil
	}
	f, err := os.OpenFile(journalPath(base), os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	var best *SlotRecord
	var page [routeSlotSize]byte
	for i := 0; i < 2; i++ {
		n, err := f.ReadAt(page[:], int64(i*routeSlotSize))
		if err != nil && err != io.EOF || n < 8 {
			continue
		}
		length := int(binary.LittleEndian.Uint32(page[:4]))
		if length <= 0 || length > n-8 {
			continue
		}
		data := page[8 : 8+length]
		if binary.LittleEndian.Uint32(page[4:8]) != crc32.ChecksumIEEE(data) {
			continue
		}
		var rec SlotRecord
		if json.Unmarshal(data, &rec) != nil || rec.App != base.App || rec.PID != base.PID || rec.ProxyPort != base.ProxyPort || rec.Journal != base.Journal || rec.Generation < base.Generation || int(rec.Generation%2) != i {
			continue
		}
		if best == nil || rec.Generation > best.Generation {
			best = &rec
		}
	}
	return normalizeSlotRecord(best)
}
