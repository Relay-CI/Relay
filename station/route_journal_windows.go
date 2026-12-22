package main

// Windows-side proxies use atomic replacement. Linux journals are only
// consumed by the native daemon, including when accessed from Windows.
func initializeJournal(*SlotRecord) error { return nil }
func removeStaleJournals(*SlotRecord)     {}
func saveRouteSwap(rec *SlotRecord) error { return saveSlotRecord(rec) }
func readJournal(*SlotRecord) *SlotRecord { return nil }
