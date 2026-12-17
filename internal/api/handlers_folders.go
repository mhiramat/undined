package api

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
)

func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	if s.Config == nil {
		http.Error(w, "server configuration unavailable", http.StatusInternalServerError)
		return
	}

	editorCmd := s.Config.General.GetExternalEditorCmd()
	var reviewPromptFile any
	if s.Config.Review.PromptFile != "" {
		reviewPromptFile = s.Config.Review.PromptFile
	}

	res := map[string]any{
		"host":                      s.Config.General.Host,
		"port":                      s.Config.General.Port,
		"editor_cmd":                editorCmd,
		"has_external_editor":       editorCmd != "",
		"reply_use_external_editor": s.Config.General.ReplyUseExternalEditor,
		"composer_window_mode":      s.Config.General.ComposerWindowMode,
		"allow_external_fonts":      s.Config.General.AllowExternalFonts,
		"kernel_git_dir":            s.Config.General.KernelGitDir,
		"from_name":                 s.Config.SMTP.FromName,
		"from_email":                s.Config.SMTP.FromEmail,
		"user_emails":               s.messageService().SelfAddresses(),
		"signature":                 s.Config.SMTP.EffectiveSignature(),
		"patchwork_enabled":         s.Config.Patchwork.Enabled,
		"patchwork_url":             s.Config.Patchwork.URL,
		"patchwork_my_username":     s.Config.Patchwork.GetMyUsername(s.Config.SMTP.FromEmail),
		"patchwork_delegate_users":  s.Config.Patchwork.GetDelegateUsers(),
		"patchwork_can_update":      s.Config.Patchwork.GetToken() != "",
		"review_cmd":                s.Config.Review.Command,
		"review_wrapper_script":     s.Config.Review.WrapperScript,
		"review_prompt_file":        reviewPromptFile,
		"tags":                      s.Config.Tags,
		"imap_enabled":              s.Config.IMAP.Enabled,
		"gmail":                     s.buildGmailAuthStatusSnapshot(),
		"patchwork": map[string]any{
			"enabled":         s.Config.Patchwork.Enabled,
			"url":             s.Config.Patchwork.URL,
			"default_project": s.Config.Patchwork.DefaultProject,
			"username":        s.Config.Patchwork.Username,
		},
		"translate": map[string]any{
			"enabled":                 s.Config.Translate.Enabled,
			"url":                     s.Config.Translate.URL,
			"has_start_cmd":           strings.TrimSpace(s.Config.Translate.StartCmd) != "",
			"startup_timeout_seconds": s.Config.Translate.StartupTimeoutSeconds,
			"idle_timeout_seconds":    s.Config.Translate.IdleTimeoutSeconds,
			"source_lang":             s.Config.Translate.SourceLang,
			"target_lang":             s.Config.Translate.TargetLang,
			"style":                   s.Config.Translate.Style,
			"max_tokens":              s.Config.Translate.MaxTokens,
			"timeout_seconds":         s.Config.Translate.TimeoutSeconds,
		},
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetTags(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.Config.Tags)
}

func (s *Server) handleListFolders(w http.ResponseWriter, r *http.Request) {
	folders, err := s.messageService().ListFoldersWithVirtual()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, folders)
}

func (s *Server) handleSyncFullFolder(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "folderID")
	folderID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid folder ID", http.StatusBadRequest)
		return
	}

	folder, err := s.DB.GetFolderByID(folderID)
	if err != nil || folder == nil {
		http.Error(w, "Folder not found", http.StatusNotFound)
		return
	}

	syncer := s.syncer()
	if syncer == nil {
		http.Error(w, "Mail synchronizer not configured", http.StatusInternalServerError)
		return
	}

	if syncer.IsFolderSyncing(folderID) {
		http.Error(w, "Sync already in progress for this folder", http.StatusConflict)
		return
	}

	count, err := syncer.SyncFullFolder(folderID, folder.Name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	syncStatus := syncer.GetSyncStatus(folderID)
	statusStr := syncStatus.Status
	if statusStr == "" {
		statusStr = "completed"
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":        statusStr,
		"folder_id":     folderID,
		"folder_name":   folder.Name,
		"synced_count":  count,
		"removed_count": syncStatus.Removed,
	})
}

func (s *Server) handleGetFolderSyncStatus(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "folderID")
	folderID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid folder ID", http.StatusBadRequest)
		return
	}

	folder, err := s.DB.GetFolderByID(folderID)
	if err != nil || folder == nil {
		http.Error(w, "Folder not found", http.StatusNotFound)
		return
	}

	syncer := s.syncer()
	if syncer == nil {
		http.Error(w, "Mail synchronizer not configured", http.StatusInternalServerError)
		return
	}

	st := syncer.GetSyncStatus(folderID)
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleCancelFolderSync(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "folderID")
	folderID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid folder ID", http.StatusBadRequest)
		return
	}

	folder, err := s.DB.GetFolderByID(folderID)
	if err != nil || folder == nil {
		http.Error(w, "Folder not found", http.StatusNotFound)
		return
	}

	syncer := s.syncer()
	if syncer == nil {
		http.Error(w, "Mail synchronizer not configured", http.StatusInternalServerError)
		return
	}

	cancelled := syncer.CancelFolderSync(folderID)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":    "ok",
		"cancelled": cancelled,
		"folder_id": folderID,
	})
}
