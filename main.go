// main.go — Tipovačka 2.0
// Vstupní bod Go aplikace: chi router, middleware, všechny routes.
package main

import (
	"context"
	"encoding/gob"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"

	"tipovacka/config"
	"tipovacka/db"
	"tipovacka/handlers"
	"tipovacka/i18n"
	"tipovacka/middleware"
	"tipovacka/scheduler"
)

func init() {
	// gorilla/sessions uses gob to encode session values.
	// Register all types that are stored as interface{} in the session.
	gob.Register(map[string]string{}) // flash messages
	gob.Register(map[string]interface{}{})
}

// migrateSchema přidá chybějící sloupce do tabulky users (idempotentní).
func migrateSchema() {
	stmts := []string{
		`ALTER TABLE users ADD COLUMN IF NOT EXISTS is_approved BOOLEAN NOT NULL DEFAULT true`,
		`ALTER TABLE users ADD COLUMN IF NOT EXISTS is_inactive BOOLEAN NOT NULL DEFAULT false`,
		`ALTER TABLE matches ADD COLUMN IF NOT EXISTS notify_sent BOOLEAN NOT NULL DEFAULT false`,
		`ALTER TABLE user_groups ADD COLUMN IF NOT EXISTS can_see_deadline BOOLEAN NOT NULL DEFAULT false`,
		`ALTER TABLE user_groups ADD COLUMN IF NOT EXISTS can_see_odds BOOLEAN NOT NULL DEFAULT false`,
		`ALTER TABLE competitions ADD COLUMN IF NOT EXISTS fd_code VARCHAR(10) NOT NULL DEFAULT ''`,
		`ALTER TABLE users ADD COLUMN IF NOT EXISTS ui_settings TEXT`,
		`ALTER TABLE extra_questions ADD COLUMN IF NOT EXISTS answer_options TEXT`,
		`ALTER TABLE competitions ADD COLUMN IF NOT EXISTS extra_deadline TIMESTAMPTZ`,
		`ALTER TABLE competitions ADD COLUMN IF NOT EXISTS extra_reveal_at TIMESTAMPTZ`,
		`ALTER TABLE competitions ADD COLUMN IF NOT EXISTS is_hidden BOOLEAN NOT NULL DEFAULT false`,
		`ALTER TABLE competitions ADD COLUMN IF NOT EXISTS deadline TIMESTAMPTZ`,
		`ALTER TABLE matches ADD COLUMN IF NOT EXISTS competition_id BIGINT`,
		// Naplň competition_id z rounds (pro stávající data)
		`UPDATE matches m SET competition_id = r.competition_id FROM rounds r WHERE r.id = m.round_id AND m.competition_id IS NULL`,
		`ALTER TABLE extra_answers ADD COLUMN IF NOT EXISTS original_answer TEXT`,
		`CREATE TABLE IF NOT EXISTS app_config (key VARCHAR(100) PRIMARY KEY, value TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS feedback (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			message TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			is_read BOOLEAN NOT NULL DEFAULT false
		)`,
		`ALTER TABLE feedback ADD COLUMN IF NOT EXISTS image_url TEXT`,
		`CREATE TABLE IF NOT EXISTS chat_messages (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT REFERENCES users(id) ON DELETE SET NULL,
			username TEXT NOT NULL,
			message TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS chat_messages_created_at_idx ON chat_messages(created_at DESC)`,
		`ALTER TABLE matches ALTER COLUMN round_id DROP NOT NULL`,
		`ALTER TABLE competition_payments ADD COLUMN IF NOT EXISTS excluded BOOL NOT NULL DEFAULT false`,
		`CREATE TABLE IF NOT EXISTS match_odds (
			match_id   BIGINT PRIMARY KEY REFERENCES matches(id) ON DELETE CASCADE,
			bookmaker  TEXT NOT NULL DEFAULT '',
			home_odds  NUMERIC(6,2) NOT NULL DEFAULT 0,
			draw_odds  NUMERIC(6,2) NOT NULL DEFAULT 0,
			away_odds  NUMERIC(6,2) NOT NULL DEFAULT 0,
			fetched_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
	}
	for _, s := range stmts {
		if _, err := db.Pool.Exec(context.Background(), s); err != nil {
			log.Printf("[migrate] %s: %v", s, err)
		}
	}
	log.Println("[migrate] schema OK")
}

func main() {
	// Connect to DB (config loads via init() automatically)
	db.Init()
	defer db.Close()

	// Migrate schema — add columns that might be missing in older DBs
	migrateSchema()

	// Načti manuální TZ offset override z DB (nastavuje owner na /admin/time)
	handlers.LoadTZOverrideFromDB()

	// Detect which optional columns exist in the users table at runtime
	handlers.InitUserSchema()

	// Ensure admin exists (schema-aware — uses only columns that exist in DB)
	handlers.EnsureAdmin(config.AdminUsername, config.AdminPassword)

	// Init Neon sync tables
	handlers.InitNeonSyncTables()

	// Parse all templates
	tmpl := parseTemplates()

	// Init session store
	middleware.InitStore()

	// Spusť scheduler na pozadí
	ctx := context.Background()
	go scheduler.Start(ctx, db.Pool)

	// Set up router
	r := chi.NewRouter()

	// ── Middleware ──────────────────────────────────────────────────────────
	r.Use(chimw.Logger)
	r.Use(chimw.Recoverer)
	r.Use(middleware.CSRFMiddleware)

	// ── Static files ────────────────────────────────────────────────────────
	r.Handle("/static/*", http.StripPrefix("/static/", http.FileServer(http.Dir("static"))))

	// ── System endpoints ────────────────────────────────────────────────────
	r.Get("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok","app":"Tipovacka 2.0"}`))
	})

	r.Get("/service-worker.js", serviceWorkerHandler)
	r.Get("/manifest.json", manifestHandler)
	r.Get("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/static/icon.png", http.StatusMovedPermanently)
	})

	r.Get("/set-lang/{lang}", setLangHandler)

	// ── Auth ─────────────────────────────────────────────────────────────────
	r.Get("/register", handlers.RegisterForm(tmpl))
	r.Post("/register", handlers.RegisterSubmit(tmpl))
	r.Get("/login", handlers.LoginForm(tmpl))
	r.Post("/login", handlers.LoginSubmit(tmpl))
	r.Post("/logout", handlers.Logout)
	r.Get("/pending", handlers.PendingApproval(tmpl))
	r.Get("/forgot-password", handlers.ForgotPasswordForm(tmpl))
	r.Post("/forgot-password", handlers.ForgotPasswordSubmit(tmpl))
	r.Get("/reset-password/{token}", handlers.ResetPasswordForm(tmpl))
	r.Post("/reset-password/{token}", handlers.ResetPasswordSubmit(tmpl))

	// ── Tips ─────────────────────────────────────────────────────────────────
	r.Get("/", handlers.Index(tmpl))
	r.Get("/competition/{competition_id}", handlers.CompetitionDetail(tmpl))
	r.Get("/round/{round_id}", handlers.RoundRedirect)
	r.Post("/tip/submit", handlers.SubmitTip)
	r.Post("/tip/submit-ajax", handlers.SubmitTipAjax)

	// ── Match & Round API ────────────────────────────────────────────────────
	r.Get("/api/match/{match_id}/tip-distribution", handlers.MatchTipDistribution)
	r.Get("/api/round/{round_id}/summary", handlers.RoundSummary)
	r.Get("/api/stats/{comp_id}/per-round", handlers.StatsPerRound)

	// ── Offline fallback (PWA) ─────────────────────────────────────────────
	r.Get("/offline", offlineHandler)

	// ── Leaderboard ───────────────────────────────────────────────────────────
	r.Get("/leaderboard", handlers.Leaderboard(tmpl))
	r.Get("/leaderboard/chart-data", handlers.LeaderboardChartData(tmpl))
	r.Get("/leaderboard/last-update", handlers.LeaderboardLastUpdate(tmpl))
	r.Get("/api/my-rank", handlers.MyRankAPI(tmpl))
	r.Get("/leaderboard/{competition_id}", func(w http.ResponseWriter, r *http.Request) {
		compID := chi.URLParam(r, "competition_id")
		http.Redirect(w, r, "/leaderboard?competition_id="+compID, http.StatusMovedPermanently)
	})

	// ── Archive ───────────────────────────────────────────────────────────────
	r.Get("/archive", handlers.ArchiveIndex(tmpl))
	r.Get("/archive/hall-of-fame", handlers.ArchiveHallOfFame(tmpl))
	r.Get("/archive/competition/{competition_id}", handlers.ArchiveCompetition(tmpl))
	r.Get("/archive/round/{round_id}", handlers.ArchiveRoundRedirect)

	// ── Extra ─────────────────────────────────────────────────────────────────
	r.Get("/extra", handlers.ExtraView(tmpl))
	r.Post("/extra/save-ajax", handlers.ExtraSaveAjax)

	// ── Profile ───────────────────────────────────────────────────────────────
	r.Get("/profile", handlers.ProfilePage(tmpl))
	r.Post("/profile/update", handlers.ProfileUpdate)
	r.Post("/profile/password", handlers.ProfilePassword)
	r.Post("/profile/notifications", handlers.ProfileNotifications)
	r.Post("/profile/push-subscribe", handlers.ProfilePushSubscribe)
	r.Post("/profile/push-unsubscribe", handlers.ProfilePushUnsubscribe)
	r.Post("/profile/push-test", handlers.ProfilePushTest)
	r.Post("/profile/push-delete/{sub_id}", handlers.ProfilePushDelete)
	r.Get("/profile/appearance", handlers.ProfileAppearance(tmpl))
	r.Post("/profile/appearance", handlers.ProfileAppearanceSave)
	r.Post("/profile/appearance/reset", handlers.ProfileAppearanceReset)
	r.Post("/profile/avatar", handlers.ProfileAvatarUpload)
	r.Post("/profile/avatar/delete", handlers.ProfileAvatarDelete)

	// ── Stats ─────────────────────────────────────────────────────────────────
	r.Get("/stats", handlers.StatsRedirect)
	r.Get("/stats/{competition_id}", handlers.StatsDetail(tmpl))
	r.Get("/stats/{competition_id}/extended", handlers.StatsExtended(tmpl))
	r.Get("/stats/{competition_id}/vs/{other_user_id}", handlers.StatsVs(tmpl))

	// ── Achievements ──────────────────────────────────────────────────────────
	r.Get("/achievements", handlers.AchievementsPage(tmpl))

	// ── Feedback ──────────────────────────────────────────────────────────────
	r.Get("/feedback", handlers.FeedbackPage(tmpl))
	r.Post("/feedback/submit", handlers.FeedbackSubmit)

	// ── Pages ─────────────────────────────────────────────────────────────────
	r.Get("/info", handlers.InfoPage(tmpl))
	r.Get("/pravidla", handlers.PravidlaPage(tmpl))

	// ── Admin ─────────────────────────────────────────────────────────────────
	r.Get("/admin", handlers.AdminDashboard(tmpl))
	r.Get("/admin/competitions", handlers.AdminCompetitionsList(tmpl))
	r.Get("/admin/competitions/new", handlers.AdminCompetitionNewForm(tmpl))
	r.Post("/admin/competitions/new", handlers.AdminCompetitionCreate)
	r.Get("/admin/competitions/{competition_id}/edit", handlers.AdminCompetitionEditForm(tmpl))
	r.Post("/admin/competitions/{competition_id}/edit", handlers.AdminCompetitionEditSubmit)
	r.Post("/admin/competitions/{competition_id}/toggle", handlers.AdminCompetitionToggle)
	r.Post("/admin/competitions/{competition_id}/set-deadline", handlers.AdminCompetitionSetDeadline)
	r.Post("/admin/competitions/{competition_id}/delete", handlers.AdminCompetitionDelete)
	r.Post("/admin/competitions/{competition_id}/sort-order", handlers.AdminCompetitionSortOrder)

	// Admin users
	r.Get("/admin/users", handlers.AdminUsersList(tmpl))
	r.Get("/admin/users/new", handlers.AdminUserNewForm(tmpl))
	r.Post("/admin/users/new", handlers.AdminUserNewSubmit(tmpl))
	r.Get("/admin/users/{user_id}/edit", handlers.AdminUserEditForm(tmpl))
	r.Post("/admin/users/{user_id}/edit", handlers.AdminUserEditSubmit(tmpl))
	r.Post("/admin/users/{user_id}/approve", handlers.AdminUserApprove)
	r.Post("/admin/users/{user_id}/block", handlers.AdminUserBlock)
	r.Post("/admin/users/{user_id}/unblock", handlers.AdminUserUnblock)
	r.Post("/admin/users/{user_id}/toggle-admin", handlers.AdminUserToggleAdmin)
	r.Post("/admin/users/{user_id}/toggle-owner", handlers.AdminUserToggleOwner)
	r.Post("/admin/users/{user_id}/toggle-inactive", handlers.AdminUserToggleInactive)
	r.Post("/admin/users/{user_id}/toggle-hidden", handlers.AdminUserToggleHidden)
	r.Post("/admin/users/{user_id}/delete", handlers.AdminUserDelete)
	r.Post("/admin/users/{user_id}/reset-password", handlers.AdminUserResetPassword)
	r.Post("/admin/users/{user_id}/set-password", handlers.AdminUserSetPassword)
	r.Post("/admin/users/{user_id}/set-role", handlers.AdminUserSetRole)
	r.Post("/admin/users/{user_id}/send-welcome", handlers.AdminUserSendWelcome)
	r.Post("/admin/users/bulk-action", handlers.AdminUsersBulkAction)

	// Admin manual page
	r.Get("/admin/manual", handlers.AdminManual(tmpl))
	r.Get("/admin/code-map", handlers.AdminCodeMap(tmpl))
	r.Get("/admin/error-map", handlers.AdminErrorMap(tmpl))

	// Admin rounds (přesměrování na competition matches — kola jsou odstraněna)
	r.Get("/admin/competitions/{competition_id}/rounds", handlers.AdminRoundsList(tmpl))
	r.Post("/admin/competitions/{competition_id}/rounds/new", handlers.AdminRoundCreate)
	r.Post("/admin/rounds/{round_id}/edit", handlers.AdminRoundEdit)
	r.Post("/admin/rounds/{round_id}/toggle", handlers.AdminRoundToggle)
	r.Post("/admin/rounds/{round_id}/notify-new", handlers.AdminRoundNotifyNew)

	// Admin matches
	r.Get("/admin/competitions/{competition_id}/matches", handlers.AdminMatchesList(tmpl))
	r.Post("/admin/competitions/{competition_id}/matches/new", handlers.AdminMatchCreate)
	// Backward compat: staré round-based URL přesměruje na admin
	r.Get("/admin/rounds/{round_id}/matches", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin", http.StatusMovedPermanently)
	})
	r.Post("/admin/rounds/{round_id}/matches/new", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
	})
	r.Post("/admin/matches/{match_id}/edit", handlers.AdminMatchEdit)
	r.Post("/admin/matches/{match_id}/set-result", handlers.AdminMatchSetResult)
	r.Post("/admin/matches/{match_id}/clear-result", handlers.AdminMatchClearResult)
	r.Post("/admin/matches/{match_id}/delete", handlers.AdminMatchDelete)
	r.Post("/admin/matches/{match_id}/set-date", handlers.AdminMatchSetDate)
	r.Post("/admin/matches/{match_id}/notify-now", handlers.AdminMatchNotifyNow)
	r.Post("/admin/competitions/{competition_id}/extra-notify", handlers.AdminExtraNotifyNow)
	r.Post("/admin/matches/{match_id}/set-tip", handlers.AdminSetTip)
	r.Post("/admin/tips/set-ajax", handlers.AdminSetTip) // alias (Python URL)
	r.Post("/admin/competitions/{competition_id}/users/{user_id}/remove-tips", handlers.AdminRemoveUserTips)
	r.Get("/admin/unscored", handlers.AdminUnscored(tmpl))
	r.Get("/admin/unscored-count", handlers.AdminUnscoredCount)
	// Global bulk results view (all active competitions)
	r.Get("/admin/results", handlers.AdminBulkResultsForm(tmpl))
	r.Post("/admin/results", handlers.AdminBulkResultsSubmit)
	// Backward compat: staré round-based bulk-results
	r.Get("/admin/rounds/{round_id}/bulk-results", handlers.AdminBulkResultsForm(tmpl))
	r.Post("/admin/rounds/{round_id}/bulk-results", handlers.AdminBulkResultsSubmit)
	r.Post("/admin/competitions/{competition_id}/add-match", handlers.AdminQuickAddMatchAjax)

	// Admin teams
	r.Get("/admin/teams", handlers.AdminTeamsList(tmpl))
	r.Post("/admin/teams/new", handlers.AdminTeamCreate)
	r.Post("/admin/teams/{team_id}/edit", handlers.AdminTeamEdit)
	r.Post("/admin/teams/{team_id}/delete", handlers.AdminTeamDelete)
	r.Post("/admin/teams/bulk-delete", handlers.AdminTeamBulkDelete)
	r.Post("/admin/teams/{team_id}/merge", handlers.AdminTeamMerge)
	r.Post("/admin/teams/import-csv", handlers.AdminTeamsImportCSV)
	r.Post("/admin/teams/import-xlsx", handlers.AdminTeamsImportXLSX)
	r.Get("/admin/teams/orphans", handlers.AdminTeamOrphans(tmpl))
	r.Post("/admin/teams/orphans/bulk", handlers.AdminTeamOrphansBulk)
	r.Get("/admin/teams/dupes", handlers.AdminTeamDupes(tmpl))
	r.Post("/admin/teams/merge-bulk", handlers.AdminTeamMergeBulk)
	r.Get("/admin/teams/assign", handlers.AdminTeamBulkAssign(tmpl))
	r.Post("/admin/teams/assign", handlers.AdminTeamBulkAssignPost)
	r.Get("/admin/teams/workspace", handlers.AdminTeamWorkspace(tmpl))
	r.Get("/admin/competitions/{competition_id}/teams", handlers.AdminCompetitionTeamsForm(tmpl))
	r.Post("/admin/competitions/{competition_id}/teams", handlers.AdminCompetitionTeamsSave)
	r.Get("/admin/competitions/{competition_id}/teams.json", handlers.AdminCompetitionTeamsJSON)
	r.Get("/admin/roster", handlers.AdminRosterMatrix(tmpl))
	r.Post("/admin/roster/toggle", handlers.AdminRosterToggle)

	// Admin OCR (výsledky paste import)
	r.Get("/admin/ocr", handlers.AdminOCRForm(tmpl))
	r.Post("/admin/ocr/parse", handlers.AdminOCRParse(tmpl))
	r.Post("/admin/ocr/confirm", handlers.AdminOCRConfirm)
	r.Post("/admin/ocr/cancel", handlers.AdminOCRCancel)

	// Admin rozcestník — přidat zápasy
	r.Get("/admin/add-matches", handlers.AdminAddMatchesHub(tmpl))
	r.Post("/admin/rounds/quick-new", handlers.AdminRoundQuickNew) // redirect stub

	// Admin hromadné smazání zápasů podle data
	r.Get("/admin/matches/bulk-delete-by-date", handlers.AdminMatchBulkDeleteByDateForm(tmpl))
	r.Post("/admin/matches/bulk-delete-by-date", handlers.AdminMatchBulkDeleteByDate)

	// Admin hromadný import budoucích zápasů
	r.Get("/admin/matches/import", handlers.AdminMatchImportForm(tmpl))
	r.Get("/admin/matches/import/template", handlers.AdminMatchImportTemplate)
	r.Post("/admin/matches/import/parse", handlers.AdminMatchImportParse(tmpl))
	r.Post("/admin/matches/import/confirm", handlers.AdminMatchImportConfirm)
	r.Post("/admin/matches/import/cancel", handlers.AdminMatchImportCancel)

	// Admin API import
	r.Get("/admin/api/competitions", handlers.AdminAPICompetitions)
	r.Post("/admin/odds/refresh", handlers.AdminOddsRefresh)
	r.Get("/admin/odds/list", handlers.AdminOddsList(tmpl))
	r.Get("/admin/odds/raw", handlers.AdminOddsRaw(tmpl))
	r.Get("/admin/odds/preview", handlers.AdminOddsPreview(tmpl))
	r.Get("/admin/odds/map", handlers.AdminOddsMapForm(tmpl))
	r.Post("/admin/odds/map", handlers.AdminOddsMapSubmit)
	r.Get("/admin/api/hockey-leagues", handlers.AdminAPIHockeyLeagues)
	r.Get("/admin/api/hockey-seasons", handlers.AdminAPIHockeySeasons)
	r.Get("/admin/api/rounds", handlers.AdminAPIRounds)
	r.Get("/admin/api/preview", handlers.AdminAPIPreview)
	r.Get("/admin/api/team-resolve", handlers.AdminAPITeamResolve)
	r.Post("/admin/api/team-alias", handlers.AdminAPITeamAlias)
	r.Post("/admin/api/import", handlers.AdminAPIImport)
	r.Post("/admin/api/update-results", handlers.AdminAPIUpdateResults)

	// Admin platby
	r.Get("/admin/payments", handlers.AdminPaymentOverview(tmpl))
	r.Get("/admin/payments/{comp_id}", handlers.AdminPaymentDetail(tmpl))
	r.Post("/admin/payments/{comp_id}/{user_id}/toggle-paid", handlers.AdminPaymentToggle)
	r.Post("/admin/payments/{comp_id}/{user_id}/toggle-exclude", handlers.AdminPaymentExclude)
	r.Post("/admin/payments/{comp_id}/set-reminder-date", handlers.AdminPaymentSetReminderDate)
	r.Post("/admin/payments/{comp_id}/send-reminder", handlers.AdminPaymentSendReminder)
	r.Post("/admin/payments/{comp_id}/save-settings", handlers.AdminPaymentSaveSettings)
	r.Post("/admin/payments/{comp_id}/upload-qr/{num}", handlers.AdminPaymentUploadQR)
	r.Post("/admin/payments/{comp_id}/delete-qr/{num}", handlers.AdminPaymentDeleteQR)
	r.Get("/api/payment-reminder", handlers.AdminPaymentReminderAPI)

	// Admin audit
	r.Get("/admin/history", handlers.AdminHistory(tmpl))
	r.Get("/admin/audit", handlers.AdminAuditLog(tmpl))
	r.Post("/admin/audit/{entry_id}/undo", handlers.AdminAuditUndo)

	// Admin pravidla
	r.Get("/admin/pravidla/edit", handlers.AdminPravidlaEditForm(tmpl))
	r.Post("/admin/pravidla/edit", handlers.AdminPravidlaEditSubmit)
	r.Post("/admin/pravidla/reset", handlers.AdminPravidlaReset)

	// Admin deadline alerts
	r.Get("/admin/deadline-alerts", handlers.AdminDeadlineAlerts)

	// Admin IO (import/export overview)
	r.Get("/admin/io", handlers.AdminIO(tmpl))

	// Admin CSV exports
	r.Get("/admin/tips/{competition_id}/export", handlers.AdminTipsExportCSV)
	r.Get("/admin/export/csv", handlers.AdminGeneralExportCSV)

	// Admin CSV import (tipy)
	r.Get("/admin/tips/{competition_id}/import", handlers.AdminTipsImportForm(tmpl))
	r.Post("/admin/tips/{competition_id}/import", handlers.AdminTipsImportSubmit(tmpl))

	// Admin XLSX exports
	r.Get("/admin/export/xlsx", handlers.AdminGeneralExportXLSX)

	// Admin health dashboard
	r.Get("/admin/health-dashboard", handlers.AdminHealthDashboard(tmpl))

	// Keep Alive
	r.Get("/admin/keepalive", handlers.AdminKeepalive(tmpl))
	r.Post("/admin/keepalive/enable", handlers.AdminKeepaliveEnable)
	r.Post("/admin/keepalive/disable", handlers.AdminKeepaliveDisable)

	// Neon Sync
	r.Get("/admin/neon-sync", handlers.AdminNeonSync(tmpl))
	r.Post("/admin/neon-sync/run", handlers.AdminNeonSyncRun)
	r.Post("/admin/neon-sync/settings", handlers.AdminNeonSyncSettings)

	// Hromadný email
	r.Get("/admin/email", handlers.AdminEmailForm(tmpl))
	r.Post("/admin/email/send", handlers.AdminEmailSend(tmpl))

	// Platby
	r.Get("/admin/payments", handlers.AdminPaymentOverview(tmpl))
	r.Get("/admin/payments/{comp_id}", handlers.AdminPaymentDetail(tmpl))
	r.Post("/admin/payments/{comp_id}/toggle", handlers.AdminPaymentToggle)
	r.Post("/admin/payments/{comp_id}/send-reminder", handlers.AdminPaymentSendReminder)
	r.Post("/admin/payments/{comp_id}/save-settings", handlers.AdminPaymentSaveSettings)
	r.Post("/admin/payments/{comp_id}/upload-qr/{num}", handlers.AdminPaymentUploadQR)
	r.Post("/admin/payments/{comp_id}/delete-qr/{num}", handlers.AdminPaymentDeleteQR)

	// User merge
	r.Get("/admin/users/merge", handlers.AdminUserMergeForm(tmpl))
	r.Post("/admin/users/merge", handlers.AdminUserMerge)

	// Time diagnostics
	r.Get("/admin/time", handlers.AdminTimeDiag(tmpl))
	r.Post("/admin/time/offset", handlers.AdminTimeSetOffset)

	// User import
	r.Get("/admin/users/import", handlers.AdminUserImportForm(tmpl))
	r.Post("/admin/users/import", handlers.AdminUserImportSubmit)

	// Admin extra questions
	r.Get("/admin/extra/{competition_id}/questions/new", handlers.AdminExtraQuestionNewForm(tmpl))
	r.Post("/admin/extra/{competition_id}/questions/new", handlers.AdminExtraQuestionNewSubmit)
	r.Post("/admin/extra/questions/{question_id}/delete", handlers.AdminExtraQuestionDelete)
	r.Post("/admin/extra/questions/{question_id}/toggle-close", handlers.AdminExtraQuestionToggleClose)
	r.Get("/admin/extra/{competition_id}/answers", handlers.AdminExtraAnswersView(tmpl))
	r.Post("/admin/extra/{competition_id}/answers", handlers.AdminExtraAnswersSave)
	r.Post("/admin/extra/{competition_id}/auto-evaluate", handlers.AdminExtraAutoEvaluate)
	r.Get("/admin/extra/{competition_id}/export", handlers.AdminExtraExport)
	r.Post("/admin/extra/{competition_id}/import", handlers.AdminExtraImport)
	r.Post("/admin/extra/{competition_id}/deadline-settings", handlers.AdminExtraDeadlineSettings)
	r.Post("/admin/extra/answers/set-ajax", handlers.AdminSetExtraAnswerAjax)
	r.Post("/admin/extra/questions/{question_id}/set-correct-group", handlers.AdminExtraSetCorrectGroup)
	r.Post("/admin/extra/questions/{question_id}/merge-answers", handlers.AdminExtraMergeAnswers)
	r.Post("/admin/extra/questions/{question_id}/unmerge-answers", handlers.AdminExtraUnmergeAnswers)
	r.Post("/admin/extra/questions/{question_id}/save-correct", handlers.AdminExtraSaveCorrect)
	r.Post("/admin/extra/questions/{question_id}/add-correct-variant", handlers.AdminExtraAddCorrectVariant)
	r.Post("/admin/extra/questions/{question_id}/set-pts-for-correct", handlers.AdminExtraSetPtsForCorrect)
	r.Post("/admin/extra/questions/{question_id}/clear-correct", handlers.AdminExtraClearCorrect)
	r.Get("/admin/extra/teams-ajax", handlers.AdminExtraTeamsAjax)

	// Admin feedback
	r.Get("/admin/feedback", handlers.AdminFeedbackPage(tmpl))
	r.Get("/admin/feedback/unread-count", handlers.AdminFeedbackUnreadCount)
	r.Post("/admin/feedback/{id}/read", handlers.AdminFeedbackMarkRead)
	r.Post("/admin/feedback/read-all", handlers.AdminFeedbackMarkAllRead)

	// Admin groups (Owner only)
	r.Get("/admin/groups", handlers.AdminGroupsList(tmpl))
	r.Post("/admin/groups/new", handlers.AdminGroupsNew)
	r.Post("/admin/groups/{group_id}/delete", handlers.AdminGroupsDelete)
	r.Post("/admin/groups/{group_id}/toggle-hidden", handlers.AdminGroupsToggleHidden)
	r.Post("/admin/groups/{group_id}/toggle-deadline", handlers.AdminGroupsToggleDeadline)
	r.Post("/admin/groups/{group_id}/toggle-odds", handlers.AdminGroupsToggleOdds)
	r.Post("/admin/groups/{group_id}/add-member", handlers.AdminGroupsAddMember)
	r.Post("/admin/groups/{group_id}/remove-member/{user_id}", handlers.AdminGroupsRemoveMember)

	// ── Start server ─────────────────────────────────────────────────────────
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	addr := ":" + port
	fmt.Printf("[Tipovačka 3.0] Listening on %s\n", addr)
	if err := http.ListenAndServe(addr, r); err != nil {
		log.Fatal(err)
	}
}

// ensureAdmin is now handled by handlers.EnsureAdmin (schema-aware version).

// parseTemplates loads all templates from the templates/ directory recursively.
// Template names use forward-slash relative paths, e.g. "auth/login.html".
func parseTemplates() *template.Template {
	allFiles := globRecursive("templates", "*.html")
	t := template.New("root").Funcs(templateFuncs())
	for _, f := range allFiles {
		content, err := os.ReadFile(f)
		if err != nil {
			log.Printf("[templates] Cannot read %s: %v", f, err)
			continue
		}
		// Relativní cesta od templates/ — použij jako název šablony
		rel, err := filepath.Rel("templates", f)
		if err != nil {
			rel = filepath.Base(f)
		}
		name := filepath.ToSlash(rel) // vždy lomítka (i na Windows)
		_, err = t.New(name).Parse(string(content))
		if err != nil {
			log.Printf("[templates] Parse error in %s: %v", name, err)
		}
	}
	return t
}

func globRecursive(root, pattern string) []string {
	var results []string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		matched, _ := filepath.Match(pattern, filepath.Base(path))
		if matched {
			results = append(results, path)
		}
		return nil
	})
	return results
}

func templateFuncs() template.FuncMap {
	pragLoc, err := time.LoadLocation("Europe/Prague")
	if err != nil {
		pragLoc = time.UTC
	}
	return template.FuncMap{
		"safeHTML": func(s string) template.HTML { return template.HTML(s) },
		"add":      func(a, b int) int { return a + b },
		"sub":      func(a, b int) int { return a - b },
		"mul":      func(a, b int) int { return a * b },
		"mod":      func(a, b int) int { return a % b },
		"abs":      func(a int) int { if a < 0 { return -a }; return a },
		// splitPipe splits a string by | and trims whitespace
		"splitPipe": func(s string) []string {
			parts := strings.Split(s, "|")
			var out []string
			for _, p := range parts {
				p = strings.TrimSpace(p)
				if p != "" {
					out = append(out, p)
				}
			}
			return out
		},
		// splitComma splits a string by comma and trims whitespace
		"splitComma": func(s string) []string {
			parts := strings.Split(s, ",")
			var out []string
			for _, p := range parts {
				p = strings.TrimSpace(p)
				if p != "" {
					out = append(out, p)
				}
			}
			return out
		},
		// seq generates []int{from, from+1, ..., to}
		"seq": func(from, to int) []int {
			if to < from {
				return nil
			}
			s := make([]int, to-from+1)
			for i := range s {
				s[i] = from + i
			}
			return s
		},
		// derefStr safely dereferences *string
		"derefStr": func(p *string) string {
			if p == nil {
				return ""
			}
			return *p
		},
		// intVal dereferences *int safely; returns 0 if nil
		"intVal": func(p *int) int {
			if p == nil {
				return 0
			}
			return *p
		},
		// strVal dereferences *string safely; returns "" if nil
		"strVal": func(p *string) string {
			if p == nil {
				return ""
			}
			return *p
		},
		// isNilInt reports whether a *int pointer is nil
		"isNilInt": func(p *int) bool { return p == nil },
		// coalesce returns b if a is nil or empty, otherwise dereferences a
		"coalesce": func(a *string, b string) string {
			if a != nil && *a != "" {
				return *a
			}
			return b
		},
		// absInt returns the absolute value of an int
		"absInt": func(n int) int {
			if n < 0 {
				return -n
			}
			return n
		},
		// sameWinner checks if tipH:tipA predicts the same outcome (home/draw/away) as matchH:matchA
		"sameWinner": func(tipH, tipA, matchH, matchA int) bool {
			tipRes := 0
			if tipH > tipA {
				tipRes = 1
			} else if tipA > tipH {
				tipRes = -1
			}
			matchRes := 0
			if matchH > matchA {
				matchRes = 1
			} else if matchA > matchH {
				matchRes = -1
			}
			return tipRes == matchRes
		},
		// truncate shortens a string to max n runes and adds "…" if longer
		"truncate": func(s string, n int) string {
			r := []rune(s)
			if len(r) <= n {
				return s
			}
			return string(r[:n]) + "…"
		},
		// tr translates a key to the given language (CS/EN)
		"tr": func(lang, key string) string {
			return i18n.Tr(lang, key)
		},
		// trc auto-translates DB content (competition names, extra questions…)
		"trc": func(lang, text string) string {
			return i18n.Trc(lang, text)
		},
		// splitLines splits a string by newlines and returns non-empty trimmed lines
		"splitLines": func(s string) []string {
			parts := strings.Split(s, "\n")
			var out []string
			for _, p := range parts {
				p = strings.TrimSpace(p)
				if p != "" {
					out = append(out, p)
				}
			}
			return out
		},
		// lower converts string to lowercase (for data-name search)
		"lower": strings.ToLower,
		// sportBadge maps a sport code to an emoji + name badge
		"sportBadge": func(sport string) string {
			switch strings.ToLower(sport) {
			case "hockey", "hokej", "ice_hockey":
				return "🏒 Hokej"
			case "football", "fotbal", "soccer":
				return "⚽ Fotbal"
			case "basketball", "basketbal":
				return "🏀 Basketbal"
			case "tennis", "tenis":
				return "🎾 Tenis"
			default:
				return sport
			}
		},
		// initials extracts up to 2 uppercase initials from a team name
		"initials": func(name string) string {
			parts := strings.Fields(name)
			if len(parts) == 0 {
				return "?"
			}
			r0 := []rune(strings.ToUpper(parts[0]))
			if len(r0) == 0 {
				return "?"
			}
			if len(parts) == 1 {
				if len(r0) >= 2 {
					return string(r0[:2])
				}
				return string(r0[:1])
			}
			r1 := []rune(strings.ToUpper(parts[1]))
			if len(r1) == 0 {
				return string(r0[:1])
			}
			return string(r0[:1]) + string(r1[:1])
		},
		// fmtTime formats a *time.Time pointer using the given layout; returns "" for nil
		"fmtTime": func(t *time.Time, layout string) string {
			if t == nil {
				return ""
			}
			return t.In(time.Local).Format(layout)
		},
		// fmtPrague formátuje *time.Time — DB ukládá TIMESTAMP WITHOUT TIME ZONE
		// jako Prague wall-clock (pgx v5 vrátí stejnou hodnotu labelovanou UTC),
		// proto žádná timezone konverze není potřeba.
		"fmtPrague": func(t *time.Time, layout string) string {
			if t == nil {
				return ""
			}
			return t.Format(layout)
		},
		// fmtISO formats a *time.Time as ISO 8601 string with Prague timezone offset for JS countdown.
		// DB stores TIMESTAMP WITHOUT TIME ZONE as Prague wall-clock (pgx v5 returns e.g. time.Time{16:20 UTC}).
		// Reconstruct as real Prague time so JS countdown fires at the correct local moment.
		"fmtISO": func(t *time.Time) string {
			if t == nil {
				return ""
			}
			// t is Prague wall-clock labeled as UTC — rebuild with Prague location
			prgTime := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), pragLoc)
			return prgTime.Format(time.RFC3339)
		},
		// paginate vrátí slice stránek pro navigaci (čísla 1..total, -1 = "…")
		"paginate": func(current, total int) []int {
			var pages []int
			for i := 1; i <= total; i++ {
				if i == 1 || i == total || (i >= current-2 && i <= current+2) {
					pages = append(pages, i)
				} else if len(pages) > 0 && pages[len(pages)-1] != -1 {
					pages = append(pages, -1) // oddělovač "…"
				}
			}
			return pages
		},
	}
}

func setLangHandler(w http.ResponseWriter, r *http.Request) {
	lang := chi.URLParam(r, "lang")
	if lang == "cs" || lang == "en" {
		sess := middleware.GetSession(r)
		sess.Values["lang"] = lang
		_ = sess.Save(r, w)
		// Also update in DB if logged in
		user := handlers.GetCurrentUser(r)
		if user != nil {
			_, _ = db.Pool.Exec(context.Background(),
				`UPDATE users SET lang=$1 WHERE id=$2`, lang, user.ID)
		}
	}
	referer := r.Header.Get("Referer")
	if referer == "" {
		referer = "/"
	}
	http.Redirect(w, r, referer, http.StatusSeeOther)
}

// offlineHandler — jednoduchá offline záložní stránka pro PWA
func offlineHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write([]byte(`<!DOCTYPE html>
<html lang="cs">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Tipovačka — offline</title>
<style>
  *{box-sizing:border-box;margin:0;padding:0}
  body{background:#0f1923;color:#e2e8f0;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;
       display:flex;align-items:center;justify-content:center;min-height:100vh;padding:1.5rem;text-align:center}
  .card{background:#1a2d42;border:1px solid rgba(255,255,255,.1);border-radius:16px;
        padding:2.5rem 2rem;max-width:340px;width:100%}
  .icon{font-size:3.5rem;margin-bottom:1rem}
  h1{font-size:1.35rem;font-weight:700;margin-bottom:.6rem}
  p{font-size:.9rem;color:#94a3b8;line-height:1.55;margin-bottom:1.5rem}
  .btn{display:inline-block;background:#10b981;color:#fff;border:none;border-radius:8px;
       padding:.6rem 1.4rem;font-size:.95rem;font-weight:600;cursor:pointer;text-decoration:none;
       transition:background .15s}
  .btn:hover{background:#059669}
</style>
</head>
<body>
<div class="card">
  <div class="icon">📡</div>
  <h1>Jsi offline</h1>
  <p>Nepodařilo se načíst stránku.<br>Zkontroluj připojení k internetu a zkus to znovu.</p>
  <button class="btn" onclick="window.location.reload()">Zkusit znovu</button>
</div>
</body>
</html>`))
}

const serviceWorkerContent = `/* Tipovačka 3.0 — PWA service worker */
const CACHE = 'tipovacka-pwa-v5';
const OFFLINE_URL = '/offline';

self.addEventListener('install', e => {
  e.waitUntil(
    caches.open(CACHE).then(cache => cache.addAll([OFFLINE_URL])).then(() => self.skipWaiting())
  );
});

self.addEventListener('activate', e => {
  e.waitUntil(
    caches.keys().then(keys =>
      Promise.all(keys.filter(k => k !== CACHE).map(k => caches.delete(k)))
    ).then(() => self.clients.claim())
  );
});

self.addEventListener('fetch', e => {
  if (e.request.method !== 'GET') return;
  if (e.request.url.includes('/static/') || e.request.url.includes('/icon.png')) {
    e.respondWith(
      caches.open(CACHE).then(cache =>
        cache.match(e.request).then(cached =>
          cached || fetch(e.request).then(resp => {
            if (resp.ok) cache.put(e.request, resp.clone());
            return resp;
          })
        )
      )
    );
    return;
  }
  e.respondWith(
    fetch(e.request).catch(() =>
      caches.match(e.request).then(cached => cached || caches.match(OFFLINE_URL))
    )
  );
});

self.addEventListener('push', e => {
  let d = {};
  try { d = e.data ? e.data.json() : {}; } catch(err) { d = {}; }
  const title = d.title || 'Tipovačka';
  const options = {
    body: d.body || '',
    icon: '/static/icon.png',
    data: { url: d.url || '/' },
  };
  e.waitUntil(self.registration.showNotification(title, options));
});

self.addEventListener('notificationclick', e => {
  e.notification.close();
  e.waitUntil(clients.openWindow(e.notification.data.url || '/'));
});
`

func serviceWorkerHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write([]byte(serviceWorkerContent))
}

func manifestHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Write([]byte(`{
  "name": "Tipovačka 3.0",
  "short_name": "Tipovačka",
  "description": "Tipuj fotbalové zápasy se přáteli",
  "start_url": "/",
  "scope": "/",
  "display": "standalone",
  "background_color": "#0a1628",
  "theme_color": "#131f2e",
  "orientation": "any",
  "icons": [
    {"src": "/static/icon.png", "sizes": "192x192", "type": "image/png"},
    {"src": "/static/icon.png", "sizes": "512x512", "type": "image/png", "purpose": "any maskable"}
  ]
}`))
}
