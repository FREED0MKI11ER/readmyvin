package main

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/klauspost/compress/gzhttp"
	_ "modernc.org/sqlite"
)

const counterFile = "/var/www/vindecoder/counter.txt"
const dbFile = "/var/www/vindecoder/counted_vins.db"
const tsbDBFile = "/var/www/vindecoder/tsb.db"
const vpicDBFile = "/var/www/vindecoder/vpic_cache.db"
const tsbDataDir = "/var/www/vindecoder/tsb_data"
const tsbBaseURL = "https://static.nhtsa.gov/odi/ffdd/tsbs/"

const zipRetentionDays = 30

// Version is stamped at build time via -ldflags "-X main.Version=...".
var Version = "dev"

var mu sync.Mutex
var db *sql.DB
var tsbDB *sql.DB
var vpicDB *sql.DB
var countedVINs = make(map[string]bool)

var importRunning bool

func startScheduledImport() {
	// Give the server a moment to finish starting up.
	time.Sleep(10 * time.Second)

	// Only run the full import on startup when the database is empty (fresh
	// install). This keeps service restarts - e.g. auto-deploys - fast, since
	// re-parsing every TSB file takes minutes. The daily 3AM refresh below
	// still keeps the data current, and `counter import` forces one manually.
	if n := tsbRowCount(); n == 0 {
		log.Println("[Scheduler] TSB database empty; running initial import...")
		runScheduledImportOnce()
	} else if n > 0 {
		log.Printf("[Scheduler] TSB database has %d rows; skipping startup import", n)
	} else {
		log.Println("[Scheduler] Could not read TSB row count; skipping startup import")
	}

	// Then check every hour
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()

	for {
		now := <-ticker.C
		hour := now.Hour()
		// Run at 3AM
		if hour == 3 {
			runScheduledImportOnce()
		}
	}
}

// tsbRowCount returns the number of rows in the tsbs table, or -1 if it
// cannot be determined (e.g. the database is not open yet).
func tsbRowCount() int {
	if tsbDB == nil {
		return -1
	}
	var n int
	if err := tsbDB.QueryRow("SELECT COUNT(*) FROM tsbs").Scan(&n); err != nil {
		log.Printf("[Scheduler] Failed to count TSB rows: %v", err)
		return -1
	}
	return n
}

// tsbFtsReady reports whether the full-text index has been populated. Until
// `counter reindex` has been run, search falls back to a LIKE scan.
func tsbFtsReady() bool {
	if tsbDB == nil {
		return false
	}
	var n int
	if err := tsbDB.QueryRow("SELECT COUNT(*) FROM tsbs_fts").Scan(&n); err != nil {
		return false
	}
	return n > 0
}

// ftsMatchQuery turns free text into a safe FTS5 MATCH expression: each word
// becomes a quoted prefix term, implicitly AND-combined
// (e.g. "brake fail" -> "brake"* "fail"*).
func ftsMatchQuery(search string) string {
	fields := strings.FieldsFunc(search, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	parts := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.ReplaceAll(f, `"`, "")
		if f == "" {
			continue
		}
		parts = append(parts, `"`+f+`"*`)
	}
	return strings.Join(parts, " ")
}

// runReindex builds the case-insensitive vehicle index and rebuilds the FTS
// index. Run once after deploying this version: `counter reindex`.
func runReindex() {
	if err := initTSBDB(); err != nil {
		log.Fatal("Failed to init TSB database:", err)
	}
	defer tsbDB.Close()

	log.Println("Creating case-insensitive vehicle index (this can take a while)...")
	start := time.Now()
	if _, err := tsbDB.Exec(`CREATE INDEX IF NOT EXISTS idx_tsbs_vehicle_ci ON tsbs(make COLLATE NOCASE, model COLLATE NOCASE, year)`); err != nil {
		log.Fatalf("index creation failed: %v", err)
	}
	log.Printf("Vehicle index ready (%s)", time.Since(start).Round(time.Second))

	log.Println("Rebuilding full-text index (this can take a while)...")
	start = time.Now()
	if _, err := tsbDB.Exec(`INSERT INTO tsbs_fts(tsbs_fts) VALUES('rebuild')`); err != nil {
		log.Fatalf("FTS rebuild failed: %v", err)
	}
	log.Printf("Full-text index ready (%s)", time.Since(start).Round(time.Second))
	log.Println("Reindex complete.")
}

var reSupersedes = regexp.MustCompile(`(?i)\bsupersed(?:e|es|ing)\b[^0-9A-Za-z]{0,4}(?:tsb|pi|pic|pip|bulletin|document|article|#|no\.?|number)?[^0-9A-Za-z]{0,4}([A-Z0-9][A-Z0-9\-\/\.\(\)]{1,20})`)
var reSupersededBy = regexp.MustCompile(`(?i)\bsuperseded\s+by\b[^0-9A-Za-z]{0,4}(?:tsb|pi|pic|pip|bulletin|document|article|#|no\.?|number)?[^0-9A-Za-z]{0,4}([A-Z0-9][A-Z0-9\-\/\.\(\)]{1,20})`)

func normalizeDocNum(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, ".,:;#*/() ")
	return strings.ToUpper(s)
}

// supersedeRefs extracts the document numbers a description references:
// numbers this bulletin supersedes, and the number that supersedes it.
func supersedeRefs(desc string) (supersedes []string, supersededBy string) {
	for _, m := range reSupersedes.FindAllStringSubmatch(desc, -1) {
		if n := normalizeDocNum(m[1]); n != "" {
			supersedes = append(supersedes, n)
		}
	}
	if m := reSupersededBy.FindStringSubmatch(desc); m != nil {
		supersededBy = normalizeDocNum(m[1])
	}
	return supersedes, supersededBy
}

// runSupersession marks bulletins that are superseded by a newer one, plus
// older reissues that share a tsb_number with a newer row.
func runSupersession() {
	log.Println("[Supersede] Building supporting index...")
	if _, err := tsbDB.Exec(`CREATE INDEX IF NOT EXISTS idx_tsbs_make_doc ON tsbs(make, tsb_number)`); err != nil {
		log.Printf("[Supersede] index failed: %v", err)
	}

	log.Println("[Supersede] Scanning descriptions for superseded references...")
	rows, err := tsbDB.Query(`SELECT id, make, tsb_number, description FROM tsbs WHERE description LIKE '%supersed%'`)
	if err != nil {
		log.Printf("[Supersede] query failed: %v", err)
		return
	}
	type ref struct{ make, num, by string }
	var refs []ref
	for rows.Next() {
		var id int
		var make, num, desc string
		if err := rows.Scan(&id, &make, &num, &desc); err != nil {
			continue
		}
		supersedes, supersededBy := supersedeRefs(desc)
		for _, refNum := range supersedes {
			refs = append(refs, ref{make: make, num: refNum, by: num})
		}
		if supersededBy != "" {
			refs = append(refs, ref{make: make, num: num, by: supersededBy})
		}
	}
	rows.Close()

	log.Printf("[Supersede] Applying %d reference(s)...", len(refs))
	updated := 0
	for _, r := range refs {
		if r.num == "" {
			continue
		}
		res, err := tsbDB.Exec(`UPDATE tsbs SET superseded = 1, superseded_by = ? WHERE make = ? AND tsb_number = ? AND superseded = 0 AND tsb_number != ''`,
			r.by, r.make, r.num)
		if err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				updated += int(n)
			}
		}
	}
	log.Printf("[Supersede] Marked %d row(s) as superseded by reference.", updated)

	// Collapse older reissues: within the same make/model/year/tsb_number keep
	// only the newest comm_date.
	log.Println("[Supersede] Collapsing reissued duplicates...")
	res, err := tsbDB.Exec(`
		UPDATE tsbs SET superseded = 1
		WHERE superseded = 0 AND tsb_number != '' AND id IN (
			SELECT id FROM (
				SELECT id, ROW_NUMBER() OVER (
					PARTITION BY make, model, year, tsb_number ORDER BY comm_date DESC
				) AS rn
				FROM tsbs WHERE tsb_number != ''
			) WHERE rn > 1
		)`)
	if err != nil {
		log.Printf("[Supersede] collapse failed: %v", err)
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("[Supersede] Marked %d reissued row(s) as superseded.", n)
	}
}

// runRebuild performs the full accuracy migration: re-download every TSBS file
// (populating tsb_number/tsb_type/doc_date), detect supersession, build
// indexes, and rebuild the full-text index. Run once: `counter rebuild`.
func runRebuild() {
	if err := initTSBDB(); err != nil {
		log.Fatal("Failed to init TSB database:", err)
	}
	defer tsbDB.Close()

	log.Println("Re-downloading and reprocessing all TSBS files...")
	os.MkdirAll(tsbDataDir, 0755)
	files, err := fetchTSBFileList()
	if err != nil {
		log.Printf("Failed to fetch file list: %v", err)
		return
	}
	for _, file := range files {
		log.Printf("Processing %s...", file)
		if err := downloadAndProcess(file, true); err != nil {
			log.Printf("Error processing %s: %v", file, err)
		}
	}
	cleanupOldZips()

	runSupersession()

	log.Println("Creating indexes...")
	if _, err := tsbDB.Exec(`CREATE INDEX IF NOT EXISTS idx_tsbs_doc ON tsbs(make, model, year, tsb_number)`); err != nil {
		log.Printf("index failed: %v", err)
	}
	if _, err := tsbDB.Exec(`CREATE INDEX IF NOT EXISTS idx_tsbs_vehicle_ci ON tsbs(make COLLATE NOCASE, model COLLATE NOCASE, year)`); err != nil {
		log.Printf("index failed: %v", err)
	}

	log.Println("Rebuilding full-text index (this can take a while)...")
	start := time.Now()
	if _, err := tsbDB.Exec(`INSERT INTO tsbs_fts(tsbs_fts) VALUES('rebuild')`); err != nil {
		log.Fatalf("FTS rebuild failed: %v", err)
	}
	log.Printf("Full-text index ready (%s)", time.Since(start).Round(time.Second))
	log.Println("Rebuild complete.")
}

func runScheduledImportOnce() {
	if importRunning {
		log.Println("[Scheduler] Import already running, skipping")
		return
	}

	importRunning = true
	defer func() { importRunning = false }()

	log.Println("[Scheduler] Running scheduled TSB import...")

	// Re-initialize tsbDB if it's nil (e.g. first run)
	if tsbDB == nil {
		if err := initTSBDB(); err != nil {
			log.Printf("[Scheduler] Failed to init TSB database: %v", err)
			return
		}
	}
	// Do NOT close tsbDB here - it's shared with the server handler

	os.MkdirAll(tsbDataDir, 0755)

	files, err := fetchTSBFileListCached()
	if err != nil {
		log.Printf("[Scheduler] Failed to fetch file list: %v", err)
		return
	}

	if len(files) == 0 {
		log.Println("[Scheduler] No TSBS files found")
		return
	}

	log.Printf("[Scheduler] Found %d TSBS files to process", len(files))

	for _, file := range files {
		log.Printf("[Scheduler] Processing %s...", file)
		if err := downloadAndProcess(file, false); err != nil {
			log.Printf("[Scheduler] Error processing %s: %v", file, err)
		}
	}

	log.Println("[Scheduler] Import complete!")
	cleanupOldZips()
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "import":
			runTSBImport(nil)
			return
		case "cleanup":
			cleanupOldZips()
			return
		case "reindex":
			runReindex()
			return
		case "rebuild":
			runRebuild()
			return
		}
	}

	log.Println("Starting counter server...")

	if err := initDB(); err != nil {
		log.Fatal("Failed to init database:", err)
	}

	if err := initTSBDB(); err != nil {
		log.Printf("Warning: Failed to init TSB database: %v", err)
	} else {
		log.Println("TSB database initialized successfully")
	}

	if err := initVPICDB(); err != nil {
		log.Printf("Warning: Failed to init vPIC database: %v", err)
	} else {
		log.Println("vPIC VIN database initialized successfully")
	}

	log.Printf("Loaded %d previously counted VINs", len(countedVINs))

	http.HandleFunc("/counter", handler)
	http.HandleFunc("/api/tsbs", tsbHandler)
	http.HandleFunc("/api/decode-vin", decodeVINHandler)
	http.HandleFunc("/api/version", versionHandler)

	// Start scheduled TSB import (daily at 3AM)
	go startScheduledImport()

	srv := &http.Server{
		Addr:              "127.0.0.1:8097",
		Handler:           gzhttp.GzipHandler(http.DefaultServeMux),
		ReadHeaderTimeout: 15 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Println("Server listening on 127.0.0.1:8097")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server error: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("Shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("Shutdown error: %v", err)
	}
	log.Println("Stopped.")
}

func initDB() error {
	var err error
	db, err = sql.Open("sqlite", dbFile)
	if err != nil {
		return err
	}

	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS counted_vins (
		vin_hash TEXT PRIMARY KEY,
		counted_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`)
	if err != nil {
		return err
	}

	rows, err := db.Query("SELECT vin_hash FROM counted_vins")
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err == nil {
			countedVINs[hash] = true
		}
	}
	return nil
}

func initVPICDB() error {
	var err error
	vpicDB, err = sql.Open("sqlite", vpicDBFile)
	if err != nil {
		return err
	}

	_, err = vpicDB.Exec(`
		CREATE TABLE IF NOT EXISTS vin_cache (
			vin TEXT PRIMARY KEY,
			data TEXT,
			decoded_at TEXT
		)
	`)
	if err != nil {
		log.Printf("Warning: vin_cache table init failed: %v", err)
	}

	log.Println("VIN cache database initialized successfully")
	return nil
}

func initTSBDB() error {
	var err error
	tsbDB, err = sql.Open("sqlite", tsbDBFile)
	if err != nil {
		return err
	}

	// Test connection to make sure it works
	if err := tsbDB.Ping(); err != nil {
		return err
	}

	schema := `
	CREATE TABLE IF NOT EXISTS tsbs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		external_id TEXT,
		make TEXT,
		model TEXT,
		year INTEGER,
		comm_date TEXT,
		system TEXT DEFAULT '',
		description TEXT,
		created_at TEXT DEFAULT CURRENT_TIMESTAMP,
		updated_at TEXT DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(external_id, make, model, year)
	);
	CREATE INDEX IF NOT EXISTS idx_tsbs_vehicle ON tsbs(make, model, year);
	CREATE INDEX IF NOT EXISTS idx_tsbs_make ON tsbs(make);
	CREATE INDEX IF NOT EXISTS idx_tsbs_year ON tsbs(year);
	CREATE TABLE IF NOT EXISTS tsb_import_log (
		filename TEXT PRIMARY KEY,
		sha256 TEXT,
		bytes INTEGER,
		imported_at TEXT DEFAULT CURRENT_TIMESTAMP
	);
	CREATE VIRTUAL TABLE IF NOT EXISTS tsbs_fts USING fts5(description, system, content='tsbs', content_rowid='id');
	CREATE TRIGGER IF NOT EXISTS tsbs_ai AFTER INSERT ON tsbs BEGIN
		INSERT INTO tsbs_fts(rowid, description, system) VALUES (new.id, new.description, new.system);
	END;
	`
	_, err = tsbDB.Exec(schema)
	if err != nil {
		return err
	}
	ensureTSBColumns()
	return nil
}

// ensureTSBColumns adds the accuracy columns to an existing tsbs table.
// ALTER TABLE ADD COLUMN is cheap (metadata only), so this is safe to run at
// every startup.
func ensureTSBColumns() {
	want := []struct{ name, typ string }{
		{"tsb_number", "TEXT"},
		{"tsb_type", "TEXT"},
		{"doc_date", "TEXT"},
		{"superseded", "INTEGER NOT NULL DEFAULT 0"},
		{"superseded_by", "TEXT"},
	}
	existing := map[string]bool{}
	rows, err := tsbDB.Query("PRAGMA table_info(tsbs)")
	if err != nil {
		log.Printf("[Schema] table_info failed: %v", err)
		return
	}
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err == nil {
			existing[name] = true
		}
	}
	rows.Close()

	for _, c := range want {
		if existing[c.name] {
			continue
		}
		if _, err := tsbDB.Exec(fmt.Sprintf("ALTER TABLE tsbs ADD COLUMN %s %s", c.name, c.typ)); err != nil {
			log.Printf("[Schema] failed to add column %s: %v", c.name, err)
		} else {
			log.Printf("[Schema] added tsbs column %s", c.name)
		}
	}
}

func versionHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	json.NewEncoder(w).Encode(map[string]string{"version": Version})
}

func handler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")

	if r.Method == http.MethodOptions {
		return
	}

	mu.Lock()
	defer mu.Unlock()

	count := loadCount()

	if r.Method == http.MethodPost {
		var req struct {
			VinHash string `json:"vinHash"`
		}
		json.NewDecoder(r.Body).Decode(&req)

		log.Printf("POST: vinHash=%q, isCounted=%v", req.VinHash, isVINCounted(req.VinHash))

		if req.VinHash != "" && !isVINCounted(req.VinHash) {
			markVINCounted(req.VinHash)
			count++
			saveCount(count)
			log.Printf("Counted! New total: %d", count)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]int{"count": count})
}

func isVINCounted(vinHash string) bool {
	return countedVINs[vinHash]
}

func markVINCounted(vinHash string) {
	countedVINs[vinHash] = true
	_, err := db.Exec("INSERT OR IGNORE INTO counted_vins (vin_hash, counted_at) VALUES (?, ?)",
		vinHash, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		log.Printf("DB insert error: %v", err)
	}
}

func loadCount() int {
	data, err := os.ReadFile(counterFile)
	if err != nil {
		return 0
	}
	if n, err := strconv.Atoi(string(data)); err == nil && n > 0 {
		return n
	}
	return 0
}

func saveCount(n int) {
	os.WriteFile(counterFile, []byte(strconv.Itoa(n)), 0644)
}

// ===== TSB IMPORT FUNCTIONS =====

func runTSBImport(files []string) {
	if err := initTSBDB(); err != nil {
		log.Fatal("Failed to init TSB database:", err)
	}
	defer tsbDB.Close()

	log.Println("Starting TSB import...")

	os.MkdirAll(tsbDataDir, 0755)

	forceRedownload := false
	if len(os.Args) > 2 && os.Args[2] == "-force" {
		forceRedownload = true
		log.Println("Force redownload enabled")
	}

	// If no files provided, fetch from NHTSA or use hardcoded list
	if files == nil {
		var err error
		files, err = fetchTSBFileListCached()
		if err != nil {
			log.Printf("Failed to fetch file list: %v", err)
			log.Println("Using hardcoded file list as fallback")
			files = []string{
				"TSBS_RECEIVED_1995-1999.zip",
				"TSBS_RECEIVED_2000-2004.zip",
				"TSBS_RECEIVED_2005-2009.zip",
				"TSBS_RECEIVED_2010-2014.zip",
				"TSBS_RECEIVED_2015-2019.zip",
				"TSBS_RECEIVED_2020-2024.zip",
				"TSBS_RECEIVED_2025-2026.zip",
			}
		}
	}

	for _, file := range files {
		log.Printf("Processing %s...", file)
		if err := downloadAndProcess(file, forceRedownload); err != nil {
			log.Printf("Error processing %s: %v", file, err)
		}
	}

	log.Println("Import complete!")
	cleanupOldZips()
}

func downloadAndProcess(filename string, forceRedownload bool) error {
	zipPath := filepath.Join(tsbDataDir, filename)
	url := tsbBaseURL + filename

	if forceRedownload {
		if _, err := os.Stat(zipPath); err == nil {
			log.Printf("Removing old %s for forced redownload", filename)
			os.Remove(zipPath)
		}
	}

	if _, err := os.Stat(zipPath); os.IsNotExist(err) {
		log.Printf("Downloading %s...", filename)
		if err := downloadFile(url, zipPath); err != nil {
			return fmt.Errorf("download failed: %w", err)
		}
	} else {
		log.Printf("Using cached %s", filename)
	}

	sum, size, err := fileDigest(zipPath)
	if err != nil {
		return err
	}

	if !forceRedownload {
		var prev string
		if tsbDB.QueryRow("SELECT sha256 FROM tsb_import_log WHERE filename = ?", filename).Scan(&prev) == nil && prev == sum {
			log.Printf("  %s unchanged (%d bytes, sha256 %s...); skipping", filename, size, sum[:12])
			return nil
		}
	}

	if err := processZip(zipPath); err != nil {
		return err
	}
	if _, err := tsbDB.Exec("INSERT OR REPLACE INTO tsb_import_log (filename, sha256, bytes, imported_at) VALUES (?, ?, ?, ?)",
		filename, sum, size, time.Now().UTC().Format(time.RFC3339)); err != nil {
		log.Printf("  Failed to record import log for %s: %v", filename, err)
	}
	return nil
}

func fileDigest(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), n, nil
}

// fetchTSBFileList discovers available TSBS files by testing which ones exist
func fetchTSBFileList() ([]string, error) {
	year := time.Now().Year()

	candidates := []string{
		// Historical files
		"TSBS_RECEIVED_1995-1999.zip",
		"TSBS_RECEIVED_2000-2004.zip",
		"TSBS_RECEIVED_2005-2009.zip",
		"TSBS_RECEIVED_2010-2014.zip",
		"TSBS_RECEIVED_2015-2019.zip",
		"TSBS_RECEIVED_2020-2024.zip",
		// Current year files (2025-2026)
		"TSBS_RECEIVED_2025-2026.zip",
		// Extend current range by +1 to +5 years (2027-2030)
		fmt.Sprintf("TSBS_RECEIVED_2025-%d.zip", year+1),
		fmt.Sprintf("TSBS_RECEIVED_2025-%d.zip", year+2),
		fmt.Sprintf("TSBS_RECEIVED_2025-%d.zip", year+3),
		fmt.Sprintf("TSBS_RECEIVED_2025-%d.zip", year+4),
		fmt.Sprintf("TSBS_RECEIVED_2025-%d.zip", year+5),
		// Next decade (2030-2035) when range resets
		fmt.Sprintf("TSBS_RECEIVED_2030-%d.zip", year+5),
		fmt.Sprintf("TSBS_RECEIVED_2030-%d.zip", year+6),
		fmt.Sprintf("TSBS_RECEIVED_2030-%d.zip", year+7),
		fmt.Sprintf("TSBS_RECEIVED_2030-%d.zip", year+8),
		fmt.Sprintf("TSBS_RECEIVED_2030-%d.zip", year+9),
	}

	var files []string
	client := &http.Client{Timeout: 15 * time.Second}

	log.Printf("[Discovery] Checking for TSBS files...")

	for _, filename := range candidates {
		url := tsbBaseURL + filename
		req, err := http.NewRequest("HEAD", url, nil)
		if err != nil {
			log.Printf("[Discovery] %s - error creating request: %v", filename, err)
			continue
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")

		resp, err := client.Do(req)
		if err != nil {
			log.Printf("[Discovery] %s - HEAD failed: %v", filename, err)
			continue
		}
		resp.Body.Close()

		log.Printf("[Discovery] %s - Status: %d", filename, resp.StatusCode)

		if resp.StatusCode == 200 {
			files = append(files, filename)
		}
	}

	log.Printf("[Discovery] Found %d files: %v", len(files), files)

	if len(files) == 0 {
		return nil, fmt.Errorf("no TSBS files found")
	}

	sort.Strings(files)
	return files, nil
}

// fetchTSBFileListCached reuses a discovery result for up to 24h so we don't
// HEAD-probe every candidate filename on every import run.
func fetchTSBFileListCached() ([]string, error) {
	cachePath := filepath.Join(tsbDataDir, "filelist.json")
	type fileListCache struct {
		Updated time.Time `json:"updated"`
		Files   []string  `json:"files"`
	}

	if data, err := os.ReadFile(cachePath); err == nil {
		var c fileListCache
		if json.Unmarshal(data, &c) == nil && len(c.Files) > 0 && time.Since(c.Updated) < 24*time.Hour {
			log.Printf("[Discovery] using cached list (%d files, %s old)", len(c.Files), time.Since(c.Updated).Round(time.Minute))
			return c.Files, nil
		}
	}

	files, err := fetchTSBFileList()
	if err != nil {
		return nil, err
	}

	b, _ := json.Marshal(fileListCache{Updated: time.Now(), Files: files})
	if err := os.WriteFile(cachePath, b, 0644); err != nil {
		log.Printf("[Discovery] failed to cache file list: %v", err)
	}
	return files, nil
}

func downloadFile(url, path string) error {
	resp, err := http.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	out, err := os.Create(path)
	if err != nil {
		return err
	}
	defer out.Close()

	_, err = io.Copy(out, resp.Body)
	return err
}

func processZip(zipPath string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer r.Close()

	for _, f := range r.File {
		nameLower := strings.ToLower(f.Name)
		isCSV := strings.HasSuffix(nameLower, ".csv")
		isTSV := strings.HasSuffix(nameLower, ".tsv") || strings.HasSuffix(nameLower, ".txt")
		if !isCSV && !isTSV {
			continue
		}

		log.Printf("  Processing %s...", f.Name)

		rc, err := f.Open()
		if err != nil {
			continue
		}

		// Stream line by line and insert in bounded batches so we never hold a
		// whole multi-million-row file in memory (this previously OOM'd small
		// servers on the 2M+ row year-range files).
		const batchSize = 50000
		batch := make([][]string, 0, batchSize)
		scanner := bufio.NewScanner(rc)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		parsed := 0
		firstRow := true
		headerSkipped := false
		for scanner.Scan() {
			line := scanner.Text()
			if strings.TrimSpace(line) == "" {
				continue
			}
			fields := strings.Split(line, "\t")
			for i := range fields {
				fields[i] = strings.TrimSpace(fields[i])
			}
			if len(fields) > 15 {
				fields = fields[:15]
			}
			if firstRow {
				firstRow = false
				if hasHeaderRow(fields) {
					headerSkipped = true
					log.Printf("  Skipping header row")
					continue
				}
			}
			batch = append(batch, fields)
			parsed++
			if len(batch) >= batchSize {
				processRecordsPositional(batch)
				batch = make([][]string, 0, batchSize)
			}
		}
		rc.Close()
		if err := scanner.Err(); err != nil {
			log.Printf("  Scanner error: %v", err)
		}
		if len(batch) > 0 {
			processRecordsPositional(batch)
		}
		if parsed == 0 {
			log.Printf("  No records found in file")
		} else {
			log.Printf("  Parsed %d records (header: %v)", parsed, headerSkipped)
		}
	}

	return nil
}

func normalizeHeaders(headers []string) map[string]int {
	result := make(map[string]int)
	for i, h := range headers {
		result[strings.ToLower(strings.TrimSpace(h))] = i
	}
	return result
}

// Check if first row is likely data (not headers) by looking for known header patterns
func hasHeaderRow(firstRow []string) bool {
	if len(firstRow) == 0 {
		return false
	}
	first := strings.ToLower(firstRow[0])
	// Check for known header keywords
	headersToCheck := []string{"nhtsa id", "tsb/document", "make", "model", "model year", "mfr communication"}
	for _, h := range headersToCheck {
		if strings.Contains(first, h) {
			return true
		}
	}
	// Also check if first field looks like a number (likely data, not "make" or "model")
	if len(firstRow) > 3 {
		_, err := strconv.Atoi(strings.TrimSpace(firstRow[1]))
		if err == nil {
			return false // Second field is a number, this is likely data
		}
	}
	return false
}

func processRecords(records [][]string, headers map[string]int) {
	// Check if file has header row or starts with data
	if len(headers) == 0 || (len(records) > 0 && !hasHeaderRow(records[0])) {
		// File has no headers - use positional mapping based on TSV format:
		// Position: 0=Type, 1=ID, 2=Date, 3=Make, 4=Model, 5=Year, 6+=Summary
		log.Printf("    No header row detected, using positional mapping")
		processRecordsPositional(records)
		return
	}

	extIDIdx := headers["tsb/document id"]
	makeIdx := headers["make"]
	modelIdx := headers["model"]
	yearIdx := headers["model year"]
	dateIdx := headers["mfr communication date"]
	descIdx := headers["summary"]

	// Skip if required columns not found (use ok check instead of == 0)
	_, makeOk := headers["make"]
	_, modelOk := headers["model"]
	_, yearOk := headers["model year"]
	if !makeOk || !modelOk || !yearOk {
		log.Printf("    Missing required columns. Found headers: %v", func() []string {
			h := make([]string, 0, len(headers))
			for k := range headers {
				h = append(h, k)
			}
			return h
		}())
		return
	}

	tx, err := tsbDB.Begin()
	if err != nil {
		log.Printf("    Error starting transaction: %v", err)
		return
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(`
		INSERT INTO tsbs (external_id, make, model, year, comm_date, system, description, tsb_number, tsb_type, doc_date)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(external_id, make, model, year) DO UPDATE SET
			tsb_number = CASE WHEN excluded.tsb_number != '' THEN excluded.tsb_number ELSE tsbs.tsb_number END,
			tsb_type   = CASE WHEN excluded.tsb_type   != '' THEN excluded.tsb_type   ELSE tsbs.tsb_type   END,
			doc_date   = CASE WHEN excluded.doc_date   != '' THEN excluded.doc_date   ELSE tsbs.doc_date   END
	`)
	if err != nil {
		log.Printf("    Error preparing statement: %v", err)
		return
	}
	defer stmt.Close()

	count := 0
	for _, row := range records {
		if len(row) <= makeIdx || len(row) <= modelIdx || len(row) <= yearIdx {
			continue
		}

		extID := ""
		if extIDIdx > 0 && len(row) > extIDIdx {
			extID = cleanValue(row[extIDIdx])
		}
		make := cleanValue(row[makeIdx])
		model := cleanValue(row[modelIdx])

		// Debug: show first few records
		if count < 3 {
			log.Printf("    Row %d: make=%q, model=%q, year=%q", count, make, model, row[yearIdx])
		}

		year := 0
		if len(row) > yearIdx {
			year, _ = strconv.Atoi(cleanValue(row[yearIdx]))
		}

		commDate := ""
		if len(row) > dateIdx {
			commDate = cleanDate(row[dateIdx])
		}

		desc := ""
		if len(row) > descIdx {
			desc = cleanValue(row[descIdx])
		}

		if make == "" || model == "" || year == 0 {
			continue
		}

		_, err := stmt.Exec(extID, make, model, year, commDate, "", desc, extID, "", commDate)
		if err == nil {
			count++
		}
	}

	if err := tx.Commit(); err != nil {
		log.Printf("    Error committing: %v", err)
		return
	}

	log.Printf("  Inserted %d records", count)
}

// Process records using positional mapping (no headers in file)
// TSV format: Type, ID, Date, Make, Model, Year, ...Summary
func processRecordsPositional(records [][]string) {
	tx, err := tsbDB.Begin()
	if err != nil {
		log.Printf("    [Positional] Error starting transaction: %v", err)
		return
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(`
		INSERT INTO tsbs (external_id, make, model, year, comm_date, system, description, tsb_number, tsb_type, doc_date)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(external_id, make, model, year) DO UPDATE SET
			tsb_number = CASE WHEN excluded.tsb_number != '' THEN excluded.tsb_number ELSE tsbs.tsb_number END,
			tsb_type   = CASE WHEN excluded.tsb_type   != '' THEN excluded.tsb_type   ELSE tsbs.tsb_type   END,
			doc_date   = CASE WHEN excluded.doc_date   != '' THEN excluded.doc_date   ELSE tsbs.doc_date   END,
			system     = CASE WHEN (tsbs.system IS NULL OR tsbs.system = '') AND excluded.system != '' THEN excluded.system ELSE tsbs.system END
	`)
	if err != nil {
		log.Printf("    [Positional] Error preparing statement: %v", err)
		return
	}
	defer stmt.Close()

	count := 0
	for _, row := range records {
		// Need at least: external_id, make, model, year (positions 0, 7, 8, 9)
		if len(row) < 10 {
			continue
		}

		// Positional mapping based on TSV format:
		// 0=NHTSA_ID, 1=empty, 2=received_date, 3=TSB_number, 4=date, 5=TSB_code, 6=type, 7=MAKE, 8=MODEL, 9=YEAR, 10=system, 11=code, 12=component, 13+=description
		extID := cleanValue(row[0])
		make := cleanValue(row[7])
		model := cleanValue(row[8])

		tsbNumber := ""
		if len(row) > 3 {
			tsbNumber = cleanValue(row[3])
		}
		docDate := ""
		if len(row) > 4 {
			docDate = cleanDate(row[4])
		}
		tsbType := ""
		if len(row) > 6 {
			tsbType = cleanValue(row[6])
		}

		year := 0
		if len(row) > 9 {
			year, _ = strconv.Atoi(cleanValue(row[9]))
		}

		commDate := ""
		if len(row) > 2 {
			commDate = cleanDate(row[2])
		}

		system := ""
		if len(row) > 10 {
			system = cleanValue(row[10])
		}

		// Description is all remaining fields joined (from position 13 onwards)
		desc := ""
		if len(row) > 13 {
			desc = cleanValue(strings.Join(row[13:], " "))
		}

		// Insert if we have at least make or model (year can be 0/unknown)
		if make == "" && model == "" {
			continue
		}

		_, err := stmt.Exec(extID, make, model, year, commDate, system, desc, tsbNumber, tsbType, docDate)
		if err == nil {
			count++
		}
	}

	if err := tx.Commit(); err != nil {
		log.Printf("    [Positional] Error committing: %v", err)
		return
	}

	log.Printf("  [Positional] Inserted %d records", count)
}

func cleanValue(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\x00", "")
	return s
}

func cleanDate(s string) string {
	s = strings.TrimSpace(s)
	// Handle YYYYMMDD format (e.g., "20231225")
	if len(s) == 8 {
		re := regexp.MustCompile(`^\d{8}$`)
		if re.MatchString(s) {
			return s[0:4] + "-" + s[4:6] + "-" + s[6:8]
		}
	}
	// Handle ISO format YYYY-MM-DD
	re := regexp.MustCompile(`^\d{4}-\d{2}-\d{2}`)
	if re.MatchString(s) {
		return s[:10]
	}
	return ""
}

func cleanupOldZips() {
	os.MkdirAll(tsbDataDir, 0755)

	entries, err := os.ReadDir(tsbDataDir)
	if err != nil {
		log.Printf("Error reading data dir: %v", err)
		return
	}

	cutoff := time.Now().AddDate(0, 0, -zipRetentionDays)
	count := 0

	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".zip") {
			continue
		}

		info, err := entry.Info()
		if err != nil {
			continue
		}

		if info.ModTime().Before(cutoff) {
			path := filepath.Join(tsbDataDir, entry.Name())
			if err := os.Remove(path); err == nil {
				log.Printf("Removed old zip: %s", entry.Name())
				count++
			}
		}
	}

	log.Printf("Cleanup complete. Removed %d old files", count)
}

// ===== TSB API HANDLER =====

type TSBResponse struct {
	Results []TSB `json:"results"`
	Total   int   `json:"total"`
}

type TSB struct {
	ID          int    `json:"id"`
	ExternalID  string `json:"external_id"`
	Make        string `json:"make"`
	Model       string `json:"model"`
	Year        int    `json:"year"`
	CommDate    string `json:"comm_date"`
	System      string `json:"system"`
	Description string `json:"description"`
	TsbNumber   string `json:"tsb_number"`
	TsbType     string `json:"tsb_type"`
	Superseded  int    `json:"superseded"`
}

func tsbHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	if tsbDB == nil {
		http.Error(w, `{"error": "TSB database not initialized"}`, http.StatusServiceUnavailable)
		return
	}

	make := r.URL.Query().Get("make")
	model := r.URL.Query().Get("model")
	year := r.URL.Query().Get("year")
	search := r.URL.Query().Get("search")
	limit := r.URL.Query().Get("max")
	if limit == "" {
		limit = r.URL.Query().Get("limit")
	}
	offset := r.URL.Query().Get("offset")

	if make == "" || model == "" || year == "" {
		http.Error(w, `{"error": "make, model, and year are required parameters"}`, http.StatusBadRequest)
		return
	}

	yearInt, err := strconv.Atoi(year)
	if err != nil {
		http.Error(w, `{"error": "invalid year"}`, http.StatusBadRequest)
		return
	}

	limitInt := 20
	if l, err := strconv.Atoi(limit); err == nil && l > 0 && l <= 10000 {
		limitInt = l
	}

	offsetInt := 0
	if o, err := strconv.Atoi(offset); err == nil && o > 0 {
		offsetInt = o
	}

	includeSuperseded := false
	switch strings.ToLower(r.URL.Query().Get("include_superseded")) {
	case "1", "true", "yes":
		includeSuperseded = true
	}

	fts := ""
	if search != "" {
		fts = ftsMatchQuery(search)
	}
	useFts := fts != "" && tsbFtsReady()

	const groupKey = `COALESCE(NULLIF(t.tsb_number, ''), t.external_id)`
	const innerCols = `t.id, t.external_id, t.make, t.model, t.year, COALESCE(t.comm_date, '') AS comm_date, COALESCE(t.system, '') AS system, COALESCE(t.description, '') AS description, COALESCE(t.tsb_number, '') AS tsb_number, COALESCE(t.tsb_type, '') AS tsb_type, t.superseded`
	const outerCols = `id, external_id, make, model, year, comm_date, system, description, tsb_number, tsb_type, superseded`

	buildCore := func() (string, []interface{}) {
		var a []interface{}
		core := "FROM tsbs t"
		if useFts {
			core += " JOIN tsbs_fts ON tsbs_fts.rowid = t.id"
		}
		core += " WHERE t.make = ? COLLATE NOCASE AND t.model = ? COLLATE NOCASE AND t.year = ?"
		a = append(a, make, model, yearInt)
		if !includeSuperseded {
			core += " AND t.superseded = 0"
		}
		if useFts {
			core += " AND tsbs_fts MATCH ?"
			a = append(a, fts)
		} else if search != "" {
			core += " AND (t.description LIKE ? OR t.system LIKE ?)"
			a = append(a, "%"+search+"%", "%"+search+"%")
		}
		return core, a
	}

	core, coreArgs := buildCore()

	// One row per bulletin (dedupe by tsb_number), newest first.
	query := "WITH base AS (SELECT " + innerCols + ", ROW_NUMBER() OVER (PARTITION BY " + groupKey + " ORDER BY t.comm_date DESC) AS rn " + core + ") " +
		"SELECT " + outerCols + " FROM base WHERE rn = 1 ORDER BY comm_date DESC LIMIT ? OFFSET ?"
	args := append(append([]interface{}{}, coreArgs...), limitInt, offsetInt)

	countQuery := "WITH base AS (SELECT " + groupKey + " AS gk, ROW_NUMBER() OVER (PARTITION BY " + groupKey + " ORDER BY t.comm_date DESC) AS rn " + core + ") SELECT COUNT(*) FROM base WHERE rn = 1"
	countArgs := coreArgs

	rows, err := tsbDB.Query(query, args...)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error": "%v"}`, err), http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var tsbs []TSB
	for rows.Next() {
		var t TSB
		if err := rows.Scan(&t.ID, &t.ExternalID, &t.Make, &t.Model, &t.Year, &t.CommDate, &t.System, &t.Description, &t.TsbNumber, &t.TsbType, &t.Superseded); err != nil {
			continue
		}
		tsbs = append(tsbs, t)
	}

	var total int
	tsbDB.QueryRow(countQuery, countArgs...).Scan(&total)

	resp := TSBResponse{
		Results: tsbs,
		Total:   total,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func decodeVINHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")

	if r.Method == http.MethodOptions {
		return
	}

	vin := strings.ToUpper(r.URL.Query().Get("vin"))
	if vin == "" {
		http.Error(w, `{"error": "vin parameter is required"}`, http.StatusBadRequest)
		return
	}

	vin = strings.ReplaceAll(vin, " ", "")
	if len(vin) != 17 {
		http.Error(w, `{"error": "VIN must be exactly 17 characters"}`, http.StatusBadRequest)
		return
	}

	log.Printf("[VIN] Decoding: %s", vin)

	type VINResult struct {
		Results []map[string]interface{} `json:"Results"`
	}

	if vpicDB != nil {
		var cachedData string
		err := vpicDB.QueryRow("SELECT data FROM vin_cache WHERE vin = ?", vin).Scan(&cachedData)
		if err == nil {
			var cached VINResult
			if json.Unmarshal([]byte(cachedData), &cached) == nil && len(cached.Results) > 0 {
				log.Printf("[VIN] Found in local cache: %s", vin)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Local-Cache", "true")
				json.NewEncoder(w).Encode(cached)
				return
			}
		}
	}

	log.Printf("[VIN] Not in local cache, trying NHTSA API: %s", vin)
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(fmt.Sprintf("https://vpic.nhtsa.dot.gov/api/vehicles/DecodeVinValues/%s?format=json", vin))
	if err != nil {
		http.Error(w, `{"error": "Failed to decode VIN - service temporarily unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		http.Error(w, `{"error": "Failed to decode VIN - upstream error"}`, resp.StatusCode)
		return
	}

	var nhtsaResp VINResult
	if err := json.NewDecoder(resp.Body).Decode(&nhtsaResp); err != nil {
		http.Error(w, `{"error": "Failed to parse VIN response"}`, http.StatusInternalServerError)
		return
	}

	if vpicDB != nil && len(nhtsaResp.Results) > 0 {
		go func() {
			if data, err := json.Marshal(nhtsaResp); err == nil {
				if _, err := vpicDB.Exec("INSERT OR REPLACE INTO vin_cache (vin, data, decoded_at) VALUES (?, ?, ?)", vin, string(data), time.Now().UTC().Format(time.RFC3339)); err != nil {
					log.Printf("[VIN] Failed to save to local cache: %v", err)
				} else {
					log.Printf("[VIN] Saved to local cache: %s", vin)
				}
			}
		}()
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(nhtsaResp)
}
