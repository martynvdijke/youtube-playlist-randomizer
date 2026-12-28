package store

import (
	"path/filepath"
	"testing"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("Failed to open test store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestOpenAndClose(t *testing.T) {
	s := newTestStore(t)
	if s == nil {
		t.Fatal("expected non-nil store")
	}
	if s.db == nil {
		t.Fatal("expected non-nil db")
	}
}

func TestGetQuota_Default(t *testing.T) {
	s := newTestStore(t)
	q, err := s.GetQuota()
	if err != nil {
		t.Fatalf("GetQuota failed: %v", err)
	}
	if q.Used != 0 {
		t.Errorf("expected Used=0, got %d", q.Used)
	}
	if q.Limit != DefaultQuotaLimit {
		t.Errorf("expected Limit=%d, got %d", DefaultQuotaLimit, q.Limit)
	}
	expected := UsableLimit(DefaultQuotaLimit)
	if q.Remaining != expected {
		t.Errorf("expected Remaining=%d (with 5%% safety margin), got %d", expected, q.Remaining)
	}
	if q.Date == "" {
		t.Error("expected non-empty Date")
	}
}

func TestAddQuota(t *testing.T) {
	s := newTestStore(t)
	usable := UsableLimit(DefaultQuotaLimit)
	q, err := s.AddQuota(5)
	if err != nil {
		t.Fatalf("AddQuota failed: %v", err)
	}
	if q.Used != 5 {
		t.Errorf("expected Used=5, got %d", q.Used)
	}
	if q.Remaining != usable-5 {
		t.Errorf("expected Remaining=%d, got %d", usable-5, q.Remaining)
	}

	q, err = s.AddQuota(10)
	if err != nil {
		t.Fatalf("AddQuota failed: %v", err)
	}
	if q.Used != 15 {
		t.Errorf("expected Used=15, got %d", q.Used)
	}
	if q.Remaining != usable-15 {
		t.Errorf("expected Remaining=%d, got %d", usable-15, q.Remaining)
	}
}

func TestAddQuota_Exhaustion(t *testing.T) {
	s := newTestStore(t)
	usable := UsableLimit(DefaultQuotaLimit)
	_, err := s.AddQuota(usable + 100)
	if err != nil {
		t.Fatalf("AddQuota failed: %v", err)
	}
	q, err := s.GetQuota()
	if err != nil {
		t.Fatalf("GetQuota failed: %v", err)
	}
	if q.Remaining != 0 {
		t.Errorf("expected Remaining=0, got %d", q.Remaining)
	}
}

func TestSetQuotaLimit(t *testing.T) {
	s := newTestStore(t)
	if err := s.SetQuotaLimit(500); err != nil {
		t.Fatalf("SetQuotaLimit failed: %v", err)
	}
	q, err := s.GetQuota()
	if err != nil {
		t.Fatalf("GetQuota failed: %v", err)
	}
	if q.Limit != 500 {
		t.Errorf("expected Limit=500, got %d", q.Limit)
	}
}

func TestEstimateQuotaNeeded(t *testing.T) {
	s := newTestStore(t)
	tests := []struct {
		items    int
		expected int
	}{
		{0, 0},
		{1, QuotaCreatePlaylist + 1*QuotaInsertItem},
		{10, QuotaCreatePlaylist + 10*QuotaInsertItem},
		{100, QuotaCreatePlaylist + 100*QuotaInsertItem},
	}
	for _, tc := range tests {
		got := s.EstimateQuotaNeeded(tc.items)
		if got != tc.expected {
			t.Errorf("EstimateQuotaNeeded(%d) = %d, want %d", tc.items, got, tc.expected)
		}
	}
}

func TestCreateAndGetJob(t *testing.T) {
	s := newTestStore(t)
	err := s.CreateJob("job1", "pl123", "My Playlist", "My-randomized")
	if err != nil {
		t.Fatalf("CreateJob failed: %v", err)
	}

	j, err := s.GetJob("job1")
	if err != nil {
		t.Fatalf("GetJob failed: %v", err)
	}
	if j.ID != "job1" {
		t.Errorf("expected ID 'job1', got '%s'", j.ID)
	}
	if j.SourcePlaylistID != "pl123" {
		t.Errorf("expected SourcePlaylistID 'pl123', got '%s'", j.SourcePlaylistID)
	}
	if j.NewName != "My-randomized" {
		t.Errorf("expected NewName 'My-randomized', got '%s'", j.NewName)
	}
	if j.Status != "pending" {
		t.Errorf("expected Status 'pending', got '%s'", j.Status)
	}
	if j.CreatedAt == "" {
		t.Error("expected non-empty CreatedAt")
	}
	if j.UpdatedAt == "" {
		t.Error("expected non-empty UpdatedAt")
	}
	if j.UpdatedAt != j.CreatedAt {
		t.Errorf("expected UpdatedAt (%s) to equal CreatedAt (%s)", j.UpdatedAt, j.CreatedAt)
	}
}

func TestGetJob_NotFound(t *testing.T) {
	s := newTestStore(t)
	_, err := s.GetJob("nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent job")
	}
}

func TestUpdateJobStatus(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "", "test")
	if err := s.UpdateJobStatus("job1", "fetching"); err != nil {
		t.Fatalf("UpdateJobStatus failed: %v", err)
	}
	j, _ := s.GetJob("job1")
	if j.Status != "fetching" {
		t.Errorf("expected Status 'fetching', got '%s'", j.Status)
	}
	if j.UpdatedAt < j.CreatedAt {
		t.Errorf("expected UpdatedAt (%s) to be >= CreatedAt (%s)", j.UpdatedAt, j.CreatedAt)
	}
}

func TestUpdateJobProgress(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "", "test")
	if err := s.UpdateJobProgress("job1", 5, "new-pl-id"); err != nil {
		t.Fatalf("UpdateJobProgress failed: %v", err)
	}
	j, _ := s.GetJob("job1")
	if j.InsertedItems != 5 {
		t.Errorf("expected InsertedItems=5, got %d", j.InsertedItems)
	}
	if j.NewPlaylistID != "new-pl-id" {
		t.Errorf("expected NewPlaylistID 'new-pl-id', got '%s'", j.NewPlaylistID)
	}
}

func TestUpdateJobNewPlaylistID(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "", "test")
	if err := s.UpdateJobNewPlaylistID("job1", "new-pl"); err != nil {
		t.Fatalf("UpdateJobNewPlaylistID failed: %v", err)
	}
	j, _ := s.GetJob("job1")
	if j.NewPlaylistID != "new-pl" {
		t.Errorf("expected NewPlaylistID 'new-pl', got '%s'", j.NewPlaylistID)
	}
}

func TestSetJobError(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "", "test")
	if err := s.SetJobError("job1", "something went wrong"); err != nil {
		t.Fatalf("SetJobError failed: %v", err)
	}
	j, _ := s.GetJob("job1")
	if j.Status != "error" {
		t.Errorf("expected Status 'error', got '%s'", j.Status)
	}
	if j.Error != "something went wrong" {
		t.Errorf("expected Error 'something went wrong', got '%s'", j.Error)
	}
}

func TestSetJobDone(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "", "test")
	if err := s.SetJobDone("job1"); err != nil {
		t.Fatalf("SetJobDone failed: %v", err)
	}
	j, _ := s.GetJob("job1")
	if j.Status != "done" {
		t.Errorf("expected Status 'done', got '%s'", j.Status)
	}
}

func TestSaveAndGetShuffledItems(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "", "test")

	items := []string{"vid1", "vid2", "vid3"}
	if err := s.SaveShuffledItems("job1", items); err != nil {
		t.Fatalf("SaveShuffledItems failed: %v", err)
	}

	uninserted, err := s.GetUninsertedItems("job1")
	if err != nil {
		t.Fatalf("GetUninsertedItems failed: %v", err)
	}
	if len(uninserted) != 3 {
		t.Fatalf("expected 3 uninserted items, got %d", len(uninserted))
	}
	for i, item := range uninserted {
		if item.VideoID != items[i] {
			t.Errorf("item %d: expected VideoID '%s', got '%s'", i, items[i], item.VideoID)
		}
		if item.Position != i {
			t.Errorf("item %d: expected Position %d, got %d", i, i, item.Position)
		}
	}
}

func TestMarkItemInserted(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "", "test")
	s.SaveShuffledItems("job1", []string{"vid1", "vid2", "vid3"})

	if err := s.MarkItemInserted("job1", 1); err != nil {
		t.Fatalf("MarkItemInserted failed: %v", err)
	}

	uninserted, _ := s.GetUninsertedItems("job1")
	if len(uninserted) != 2 {
		t.Fatalf("expected 2 uninserted items, got %d", len(uninserted))
	}
	if uninserted[0].VideoID != "vid1" {
		t.Errorf("expected first uninserted 'vid1', got '%s'", uninserted[0].VideoID)
	}
	if uninserted[1].VideoID != "vid3" {
		t.Errorf("expected second uninserted 'vid3', got '%s'", uninserted[1].VideoID)
	}
}

func TestGetPendingJobs(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "Playlist 1", "test1")
	s.CreateJob("job2", "pl2", "Playlist 2", "test2")
	s.SetJobDone("job2")

	jobs, err := s.GetPendingJobs()
	if err != nil {
		t.Fatalf("GetPendingJobs failed: %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("expected 1 pending job, got %d", len(jobs))
	}
	if jobs[0].ID != "job1" {
		t.Errorf("expected job ID 'job1', got '%s'", jobs[0].ID)
	}
}

func TestCreateJobWithExhaustedQuota(t *testing.T) {
	s := newTestStore(t)

	// Exhaust all quota
	q, err := s.GetQuota()
	if err != nil {
		t.Fatalf("GetQuota failed: %v", err)
	}
	s.AddQuota(q.Remaining + 1)

	q, err = s.GetQuota()
	if err != nil {
		t.Fatalf("GetQuota failed: %v", err)
	}
	if q.Remaining != 0 {
		t.Fatalf("expected 0 remaining quota, got %d", q.Remaining)
	}

	err = s.CreateJob("job1", "pl123", "My Playlist", "my-randomized")
	if err != nil {
		t.Fatalf("CreateJob failed with exhausted quota: %v", err)
	}

	j, err := s.GetJob("job1")
	if err != nil {
		t.Fatalf("GetJob failed: %v", err)
	}
	if j.Status != "pending" {
		t.Errorf("expected status 'pending', got '%s'", j.Status)
	}
	if j.SourcePlaylistID != "pl123" {
		t.Errorf("expected SourcePlaylistID 'pl123', got '%s'", j.SourcePlaylistID)
	}
	if j.NewName != "my-randomized" {
		t.Errorf("expected NewName 'my-randomized', got '%s'", j.NewName)
	}
	if j.TotalItems != 0 {
		t.Errorf("expected TotalItems=0 for new job, got %d", j.TotalItems)
	}

	pending, err := s.GetPendingJobs()
	if err != nil {
		t.Fatalf("GetPendingJobs failed: %v", err)
	}
	found := false
	for _, pj := range pending {
		if pj.ID == "job1" {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected pending job to appear in GetPendingJobs results")
	}
}

func TestGetPendingJobs_IncludesZeroItemJobs(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "", "test1")

	jobs, err := s.GetPendingJobs()
	if err != nil {
		t.Fatalf("GetPendingJobs failed: %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("expected 1 pending job, got %d", len(jobs))
	}
	if jobs[0].ID != "job1" {
		t.Errorf("expected job ID 'job1', got '%s'", jobs[0].ID)
	}
	if jobs[0].TotalItems != 0 {
		t.Errorf("expected TotalItems=0, got %d", jobs[0].TotalItems)
	}
}

func TestResumeJob(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "", "test")
	s.SaveShuffledItems("job1", []string{"vid1", "vid2"})

	items, err := s.ResumeJob("job1", "new-pl-id")
	if err != nil {
		t.Fatalf("ResumeJob failed: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}

	j, _ := s.GetJob("job1")
	if j.Status != "inserting" {
		t.Errorf("expected Status 'inserting', got '%s'", j.Status)
	}
	if j.NewPlaylistID != "new-pl-id" {
		t.Errorf("expected NewPlaylistID 'new-pl-id', got '%s'", j.NewPlaylistID)
	}
}

func TestGetLatestJob_None(t *testing.T) {
	s := newTestStore(t)
	j, err := s.GetLatestJob()
	if err != nil {
		t.Fatalf("GetLatestJob failed: %v", err)
	}
	if j != nil {
		t.Fatal("expected nil job")
	}
}

func TestGetLatestJob(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "First", "test1")
	s.CreateJob("job2", "pl2", "Second", "test2")

	j, err := s.GetLatestJob()
	if err != nil {
		t.Fatalf("GetLatestJob failed: %v", err)
	}
	if j == nil {
		t.Fatal("expected non-nil job")
	}
}

func TestPersistAcrossStores(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "persist.db")

	s1, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open s1 failed: %v", err)
	}
	s1.CreateJob("job1", "pl1", "", "test")
	s1.Close()

	s2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open s2 failed: %v", err)
	}
	defer s2.Close()

	j, err := s2.GetJob("job1")
	if err != nil {
		t.Fatalf("GetJob from reopened store failed: %v", err)
	}
	if j.ID != "job1" {
		t.Errorf("expected ID 'job1', got '%s'", j.ID)
	}
}

func TestEnvironmentOverride(t *testing.T) {
	if DefaultQuotaLimit != 10000 {
		t.Errorf("expected DefaultQuotaLimit=10000, got %d", DefaultQuotaLimit)
	}
}

func TestEffectiveLimit(t *testing.T) {
	tests := []struct {
		limit    int
		expected int
	}{
		{0, 0},
		{100, 95},
		{10000, 9500},
		{200, 190},
	}
	for _, tc := range tests {
		got := UsableLimit(tc.limit)
		if got != tc.expected {
			t.Errorf("UsableLimit(%d) = %d, want %d", tc.limit, got, tc.expected)
		}
	}
}

func TestGetQuota_WithSafetyMargin(t *testing.T) {
	s := newTestStore(t)
	q, err := s.GetQuota()
	if err != nil {
		t.Fatalf("GetQuota failed: %v", err)
	}
	usable := UsableLimit(DefaultQuotaLimit)
	if q.Remaining != usable {
		t.Errorf("expected Remaining=%d (with 5%% safety margin), got %d", usable, q.Remaining)
	}
}

func TestGetQuota_UsedNearLimit(t *testing.T) {
	s := newTestStore(t)
	usable := UsableLimit(DefaultQuotaLimit)
	// Use up to exactly the usable limit
	s.AddQuota(usable)
	q, err := s.GetQuota()
	if err != nil {
		t.Fatalf("GetQuota failed: %v", err)
	}
	if q.Remaining != 0 {
		t.Errorf("expected Remaining=0 (safety margin exhausted), got %d", q.Remaining)
	}
	if q.Used != usable {
		t.Errorf("expected Used=%d, got %d", usable, q.Used)
	}
}

func TestGetQuota_UsedBeyondLimit(t *testing.T) {
	s := newTestStore(t)
	usable := UsableLimit(DefaultQuotaLimit)
	// Use more than the usable limit but less than the hard limit
	s.AddQuota(usable + 200)
	q, err := s.GetQuota()
	if err != nil {
		t.Fatalf("GetQuota failed: %v", err)
	}
	if q.Remaining != 0 {
		t.Errorf("expected Remaining=0 (over hard limit), got %d", q.Remaining)
	}
	if q.Limit != DefaultQuotaLimit {
		t.Errorf("expected Limit=%d, got %d", DefaultQuotaLimit, q.Limit)
	}
}

func TestSetJobPaused(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "", "test")
	if err := s.SetJobPaused("job1"); err != nil {
		t.Fatalf("SetJobPaused failed: %v", err)
	}
	j, _ := s.GetJob("job1")
	if j.Status != "paused" {
		t.Errorf("expected Status 'paused', got '%s'", j.Status)
	}
	if j.PausedAt == "" {
		t.Error("expected non-empty PausedAt")
	}
}

func TestGetPendingJobs_IncludesPaused(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "", "test1")
	s.SetJobPaused("job1")

	jobs, err := s.GetPendingJobs()
	if err != nil {
		t.Fatalf("GetPendingJobs failed: %v", err)
	}
	found := false
	for _, j := range jobs {
		if j.ID == "job1" {
			found = true
			if j.Status != "paused" {
				t.Errorf("expected status 'paused', got '%s'", j.Status)
			}
			if j.PausedAt == "" {
				t.Error("expected non-empty PausedAt")
			}
			break
		}
	}
	if !found {
		t.Error("expected paused job in GetPendingJobs results")
	}
}

func TestCreateJobWithMultipleSources(t *testing.T) {
	s := newTestStore(t)
	err := s.CreateJob("job1", "pl123", "", "My-randomized", "pl456", "pl789")
	if err != nil {
		t.Fatalf("CreateJob failed: %v", err)
	}
	var ids string
	err = s.db.QueryRow("SELECT COALESCE(source_playlist_ids,'') FROM jobs WHERE id = ?", "job1").Scan(&ids)
	if err != nil {
		t.Fatalf("query source_playlist_ids: %v", err)
	}
	// The primary ID is included in source_playlist_ids
	if ids != "pl123,pl456,pl789" {
		t.Errorf("expected source_playlist_ids='pl123,pl456,pl789', got %q", ids)
	}
	j, err := s.GetJob("job1")
	if err != nil {
		t.Fatalf("GetJob failed: %v", err)
	}
	if j.SourcePlaylistID != "pl123" {
		t.Errorf("expected SourcePlaylistID 'pl123', got %q", j.SourcePlaylistID)
	}
}

func TestCreateJobWithSingleSource(t *testing.T) {
	s := newTestStore(t)
	err := s.CreateJob("job1", "pl123", "", "Single")
	if err != nil {
		t.Fatalf("CreateJob failed: %v", err)
	}
	var ids string
	err = s.db.QueryRow("SELECT COALESCE(source_playlist_ids,'') FROM jobs WHERE id = ?", "job1").Scan(&ids)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	// Single source stores just the primary ID
	if ids != "pl123" {
		t.Errorf("expected source_playlist_ids='pl123', got %q", ids)
	}
}

func TestSetJobUndone(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "", "test")
	s.SetJobDone("job1")
	if err := s.SetJobUndone("job1"); err != nil {
		t.Fatalf("SetJobUndone failed: %v", err)
	}
	j, _ := s.GetJob("job1")
	if j.Status != "undone" {
		t.Errorf("expected status 'undone', got '%s'", j.Status)
	}
}

func TestSetJobUndone_AnyStatus(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "", "test")
	// SetJobUndone unconditionally sets status to 'undone'
	if err := s.SetJobUndone("job1"); err != nil {
		t.Fatalf("SetJobUndone failed: %v", err)
	}
	j, _ := s.GetJob("job1")
	if j.Status != "undone" {
		t.Errorf("expected status 'undone', got '%s'", j.Status)
	}
}

func TestGetJob_AllFields(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "MySrc", "MyDest")
	s.UpdateJobProgress("job1", 5, "new-pl-42")
	s.UpdateJobStatus("job1", "inserting")
	s.SetJobError("job1", "something broke")

	// Create a fresh job to get the error state
	s.CreateJob("job2", "pl2", "Src2", "Dest2")
	s.SetJobDone("job2")

	j, err := s.GetJob("job2")
	if err != nil {
		t.Fatalf("GetJob failed: %v", err)
	}
	if j.ID != "job2" {
		t.Errorf("expected ID 'job2', got %q", j.ID)
	}
	if j.SourcePlaylistID != "pl2" {
		t.Errorf("expected SourcePlaylistID 'pl2', got %q", j.SourcePlaylistID)
	}
	if j.SourceTitle != "Src2" {
		t.Errorf("expected SourceTitle 'Src2', got %q", j.SourceTitle)
	}
	if j.NewName != "Dest2" {
		t.Errorf("expected NewName 'Dest2', got %q", j.NewName)
	}
	if j.Status != "done" {
		t.Errorf("expected Status 'done', got %q", j.Status)
	}
	if j.CreatedAt == "" {
		t.Error("expected non-empty CreatedAt")
	}
}

func TestArchiveJob(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "", "test")

	if err := s.ArchiveJob("job1"); err != nil {
		t.Fatalf("ArchiveJob failed: %v", err)
	}

	j, _ := s.GetJob("job1")
	if !j.Archived {
		t.Error("expected job to be archived")
	}

	// Archived job should not appear in GetAllJobs
	jobs, err := s.GetAllJobs(50)
	if err != nil {
		t.Fatalf("GetAllJobs failed: %v", err)
	}
	for _, jj := range jobs {
		if jj.ID == "job1" {
			t.Error("expected archived job to be excluded from GetAllJobs")
		}
	}
}

func TestGetArchivedJobs(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "", "test1")
	s.CreateJob("job2", "pl2", "", "test2")
	s.SetJobDone("job1")
	s.SetJobDone("job2")
	s.ArchiveJob("job1")

	archived, err := s.GetArchivedJobs(50)
	if err != nil {
		t.Fatalf("GetArchivedJobs failed: %v", err)
	}
	if len(archived) != 1 {
		t.Fatalf("expected 1 archived job, got %d", len(archived))
	}
	if archived[0].ID != "job1" {
		t.Errorf("expected archived job 'job1', got '%s'", archived[0].ID)
	}
	if !archived[0].Archived {
		t.Error("expected archived job to have Archived=true")
	}
}

func TestGetArchivedJobs_Empty(t *testing.T) {
	s := newTestStore(t)
	jobs, err := s.GetArchivedJobs(50)
	if err != nil {
		t.Fatalf("GetArchivedJobs failed: %v", err)
	}
	if len(jobs) != 0 {
		t.Errorf("expected 0 archived jobs, got %d", len(jobs))
	}
}

func TestDeleteJob(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "", "test")
	s.SaveShuffledItems("job1", []string{"vid1", "vid2"})

	if err := s.DeleteJob("job1"); err != nil {
		t.Fatalf("DeleteJob failed: %v", err)
	}

	// Job should not exist
	_, err := s.GetJob("job1")
	if err == nil {
		t.Error("expected error for deleted job")
	}

	// Items should also be deleted
	items, err := s.GetUninsertedItems("job1")
	if err != nil {
		t.Fatalf("GetUninsertedItems failed: %v", err)
	}
	if len(items) != 0 {
		t.Errorf("expected 0 items for deleted job, got %d", len(items))
	}
}

func TestDeleteArchivedJob(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "", "test")
	s.ArchiveJob("job1")

	// Delete archived job
	if err := s.DeleteJob("job1"); err != nil {
		t.Fatalf("DeleteJob failed: %v", err)
	}

	// Should not appear in either list
	all, _ := s.GetAllJobs(50)
	for _, j := range all {
		if j.ID == "job1" {
			t.Error("deleted job should not appear in GetAllJobs")
		}
	}
	archived, _ := s.GetArchivedJobs(50)
	for _, j := range archived {
		if j.ID == "job1" {
			t.Error("deleted job should not appear in GetArchivedJobs")
		}
	}
}

func TestSetJobUndone_RoundTrip(t *testing.T) {
	s := newTestStore(t)
	s.CreateJob("job1", "pl1", "", "test")
	s.SetJobDone("job1")
	s.SetJobUndone("job1")
	j, _ := s.GetJob("job1")
	if j.Status != "undone" {
		t.Errorf("expected status 'undone', got '%s'", j.Status)
	}
	// Verify it's no longer in pending results
	pending, _ := s.GetPendingJobs()
	for _, pj := range pending {
		if pj.ID == "job1" {
			t.Error("expected undone job to not appear in GetPendingJobs")
		}
	}
}

func TestAuditLogMigrationIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")

	s, err := Open(path)
	if err != nil {
		t.Fatalf("first Open failed: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	// Re-open an existing database: migrations must be safe to re-run.
	s, err = Open(path)
	if err != nil {
		t.Fatalf("second Open failed: %v", err)
	}
	defer s.Close()

	rows, err := s.db.Query(`PRAGMA table_info(audit_log)`)
	if err != nil {
		t.Fatalf("table_info failed: %v", err)
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		cols[name] = true
	}
	for _, want := range []string{
		"id", "created_at", "actor_type", "actor_id", "actor_username", "actor_role",
		"auth_method", "ip", "user_agent", "action", "entity_type", "entity_id",
		"summary", "metadata", "status", "http_status",
	} {
		if !cols[want] {
			t.Errorf("audit_log missing column %q", want)
		}
	}

	idxRows, err := s.db.Query(`SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'audit_log'`)
	if err != nil {
		t.Fatalf("index query failed: %v", err)
	}
	defer idxRows.Close()
	indexes := 0
	for idxRows.Next() {
		indexes++
	}
	for _, idx := range []string{
		"idx_audit_log_created_at", "idx_audit_log_actor", "idx_audit_log_action",
		"idx_audit_log_entity", "idx_audit_log_ip",
	} {
		var name string
		if err := s.db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`, idx).Scan(&name); err != nil {
			t.Errorf("expected index %q: %v", idx, err)
		}
	}
	if indexes < 5 {
		t.Errorf("expected at least 5 audit indexes, got %d", indexes)
	}

	// Recording still works after the reopen.
	if err := s.RecordAudit(AuditEntry{Action: "test.migration", Summary: "migration test"}); err != nil {
		t.Fatalf("RecordAudit after reopen failed: %v", err)
	}
}

func TestRecordAuditAndListAuditFilters(t *testing.T) {
	s := newTestStore(t)

	entries := []AuditEntry{
		{CreatedAt: "2026-01-01T10:00:00Z", ActorType: "admin", ActorID: "admin", ActorUsername: "admin", AuthMethod: "password", IP: "203.0.113.5", Action: "auth.login.success", EntityType: "session", Summary: "admin signed in", Status: AuditStatusSuccess, HTTPStatus: 303},
		{CreatedAt: "2026-01-02T11:00:00Z", ActorType: "admin", ActorID: "admin", ActorUsername: "admin", AuthMethod: "password", IP: "203.0.113.5", Action: "job.delete", EntityType: "job", EntityID: "job-1", Summary: "admin deleted job job-1", Metadata: `{"job_id":"job-1"}`, Status: AuditStatusSuccess, HTTPStatus: 200},
		{CreatedAt: "2026-01-03T12:00:00Z", ActorType: "api_token", ActorID: "mcp", ActorUsername: "mcp", AuthMethod: "bearer", IP: "198.51.100.9", Action: "mcp.job.archive", EntityType: "job", EntityID: "job-2", Summary: "mcp archived job job-2", Status: AuditStatusFailure, HTTPStatus: 500, Metadata: "not-json"},
		{CreatedAt: "2026-01-04T13:00:00Z", ActorType: "admin", ActorID: "admin", ActorUsername: "admin", AuthMethod: "loopback", IP: "127.0.0.1", Action: "randomize.create", EntityType: "job", EntityID: "job-3", Summary: "admin started randomize", Status: AuditStatusSuccess, HTTPStatus: 202, UserAgent: "x"},
	}
	for _, e := range entries {
		if err := s.RecordAudit(e); err != nil {
			t.Fatalf("RecordAudit failed: %v", err)
		}
	}

	all, err := s.ListAudit(AuditFilter{})
	if err != nil {
		t.Fatalf("ListAudit failed: %v", err)
	}
	if len(all) != 4 {
		t.Fatalf("expected 4 entries, got %d", len(all))
	}
	// Newest first.
	if all[0].EntityID != "job-3" || all[3].EntityID != "" {
		t.Errorf("expected newest-first ordering, got first=%q last=%q", all[0].EntityID, all[3].EntityID)
	}
	if all[0].Metadata != "{}" {
		t.Errorf("expected empty metadata stored as {}, got %q", all[0].Metadata)
	}
	// Invalid metadata is normalized to valid JSON.
	if all[1].Metadata != "{}" {
		t.Errorf("expected invalid metadata normalized to {}, got %q", all[1].Metadata)
	}

	cases := []struct {
		name   string
		filter AuditFilter
		want   int
		check  func(t *testing.T, got []AuditEntry)
	}{
		{name: "actor username partial", filter: AuditFilter{Actor: "mcp"}, want: 1, check: func(t *testing.T, got []AuditEntry) {
			if got[0].Action != "mcp.job.archive" {
				t.Errorf("unexpected action %q", got[0].Action)
			}
		}},
		{name: "action exact", filter: AuditFilter{Action: "job.delete"}, want: 1, check: func(t *testing.T, got []AuditEntry) {
			if got[0].EntityID != "job-1" {
				t.Errorf("unexpected entity %q", got[0].EntityID)
			}
		}},
		{name: "action wildcard", filter: AuditFilter{Action: "mcp.%"}, want: 1},
		{name: "entity type and id", filter: AuditFilter{EntityType: "job", EntityID: "job-2"}, want: 1},
		{name: "entity type", filter: AuditFilter{EntityType: "job"}, want: 3},
		{name: "ip", filter: AuditFilter{IP: "203.0.113.5"}, want: 2},
		{name: "status", filter: AuditFilter{Status: AuditStatusFailure}, want: 1},
		{name: "date from", filter: AuditFilter{From: "2026-01-03"}, want: 2},
		{name: "date to", filter: AuditFilter{To: "2026-01-02"}, want: 2},
		{name: "date range", filter: AuditFilter{From: "2026-01-02", To: "2026-01-03"}, want: 2},
		{name: "rfc3339 from", filter: AuditFilter{From: "2026-01-04T00:00:00Z"}, want: 1},
		{name: "limit offset", filter: AuditFilter{Limit: 2, Offset: 1}, want: 2, check: func(t *testing.T, got []AuditEntry) {
			if got[0].EntityID != "job-2" || got[1].EntityID != "job-1" {
				t.Errorf("unexpected pagination result: %q, %q", got[0].EntityID, got[1].EntityID)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.ListAudit(tc.filter)
			if err != nil {
				t.Fatalf("ListAudit failed: %v", err)
			}
			if len(got) != tc.want {
				t.Fatalf("expected %d entries, got %d: %+v", tc.want, len(got), got)
			}
			if tc.check != nil {
				tc.check(t, got)
			}
		})
	}
}

func TestRecordAuditTruncatesUserAgent(t *testing.T) {
	s := newTestStore(t)
	long := make([]byte, 600)
	for i := range long {
		long[i] = 'a'
	}
	if err := s.RecordAudit(AuditEntry{Action: "test.ua", UserAgent: string(long)}); err != nil {
		t.Fatalf("RecordAudit failed: %v", err)
	}
	got, err := s.ListAudit(AuditFilter{Action: "test.ua"})
	if err != nil {
		t.Fatalf("ListAudit failed: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(got))
	}
	if len(got[0].UserAgent) > 256 {
		t.Errorf("expected User-Agent truncated to <=256, got %d", len(got[0].UserAgent))
	}
}
