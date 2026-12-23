;;; -*- Mode: Lisp; Package: user -*-
;;; claude-ide.l --- xyzzy と Claude Code を連携させる (試作版 0.1.1)
;;;
;;; 仕組み:
;;;   Claude Code CLI ──WebSocket── xyzzy-claude-bridge.exe ──標準入出力── xyzzy
;;;
;;;   中継プログラムが ~/.claude/ide/<port>.lock を作るので、Claude Code で
;;;   /ide を実行して「xyzzy」を選ぶと接続されます。
;;;
;;; 使い方:
;;;   M-x claude-ide-start        中継プログラムを起動 (ワークスペースを聞かれる)
;;;   M-x claude-ide-launch-claude  別ウィンドウで claude を起動 (自動で接続される)
;;;   M-x claude-ide-send-at-mention  選択範囲(なければ現在行)を Claude の入力欄に @参照で入れる
;;;   M-x claude-ide-stop         中継プログラムを止める
;;;
;;;   差分バッファで  C-c C-c : 採用 (提案バッファを編集してから採用してもよい)
;;;                   C-c C-k : 却下

(provide "claude-ide")
(in-package "user")

;;; ---- 設定 ----

(defvar *claude-ide-bridge-path*
  (merge-pathnames "site-lisp/claude-ide/xyzzy-claude-bridge.exe" (si:system-root))
  "中継プログラムの場所")

(defvar *claude-ide-claude-command* "claude"
  "claude-ide-launch-claude で起動するコマンド")

(defvar *claude-ide-selection-interval* 0.3
  "選択範囲を Claude に知らせる間隔(秒)")

(defvar *claude-ide-max-selection-chars* 20000
  "Claude に送る選択テキストの上限(文字数)")

(defvar *claude-ide-share-cursor* t
  "non-nil なら、選択していなくてもカーソルのあるファイルと位置を知らせる")

;;; ---- 内部状態 ----

(defvar *claude-ide-process* nil)
(defvar *claude-ide-port* nil)
(defvar *claude-ide-workspace* nil)   ; "C:/foo/bar" 形式 (末尾 / なし)
(defvar *claude-ide-pending-output* "")
(defvar *claude-ide-last-selection* nil)
(defvar *claude-ide-selection-dirty* nil)
(defvar *claude-ide-log-buffer-name* "*Claude IDE Log*")

(defvar-local claude-ide-diff-id nil)
(defvar-local claude-ide-diff-tab nil)
(defvar-local claude-ide-diff-partner nil)
(defvar-local claude-ide-diff-winconf nil)

;;; ---- 小物 ----

(defun claude-ide-log (fmt &rest args)
  (let ((buf (get-buffer-create *claude-ide-log-buffer-name*)))
    (save-excursion
      (set-buffer buf)
      (goto-char (point-max))
      (insert (apply #'format nil fmt args) "\n"))))

(defun claude-ide-strip-trailing-slash (path)
  (let ((p (map-backslash-to-slash path)))
    (if (and (> (length p) 3) (char= (char p (1- (length p))) #\/))
        (subseq p 0 (1- (length p)))
      p)))

(defun claude-ide-running-p ()
  (and *claude-ide-process*
       (eq (process-status *claude-ide-process*) :run)))

(defun claude-ide-in-workspace-p (file)
  (when (and file *claude-ide-workspace*)
    (let* ((f (map-backslash-to-slash file))
           (ws (concat *claude-ide-workspace* "/"))
           (n (length ws)))
      (and (>= (length f) n)
           (string-equal (subseq f 0 n) ws)))))

;;; ---- JSON 生成 (xyzzy -> 中継) ----
;;; xyzzy には write-string がないので、文字列の出力には princ を使う。

(defun claude-ide-json-string (s)
  (with-output-to-string (o)
    (write-char #\" o)
    (dotimes (i (length s))
      (let* ((c (char s i))
             (code (char-code c)))
        (cond ((char= c #\") (princ "\\\"" o))
              ((char= c #\\) (princ "\\\\" o))
              ((= code 10) (princ "\\n" o))
              ((= code 13) (princ "\\r" o))
              ((= code 9) (princ "\\t" o))
              ((< code 32) (format o "\\u00~2,'0X" code))
              (t (write-char c o)))))
    (write-char #\" o)))

(defun claude-ide-join (strings sep)
  (with-output-to-string (o)
    (let ((first t))
      (dolist (s strings)
        (unless first (princ sep o))
        (setq first nil)
        (princ s o)))))

;; 値: 文字列 / 整数 / (:array v ...) / 連想リスト
(defun claude-ide-json (v)
  (cond ((stringp v) (claude-ide-json-string v))
        ((integerp v) (format nil "~D" v))
        ((eq v t) "true")
        ((null v) "null")
        ((and (consp v) (eq (car v) :array))
         (concat "[" (claude-ide-join (mapcar #'claude-ide-json (cdr v)) ",") "]"))
        ((consp v)
         (concat "{"
                 (claude-ide-join
                  (mapcar #'(lambda (p)
                              (concat (claude-ide-json-string (car p)) ":"
                                      (claude-ide-json (cdr p))))
                          v)
                  ",")
                 "}"))
        (t (claude-ide-json-string (format nil "~A" v)))))

(defun claude-ide-send (alist)
  (when (claude-ide-running-p)
    (process-send-string *claude-ide-process*
                         (concat (claude-ide-json alist) "\n"))))

;;; ---- 中継からの出力を処理 ----

(defun claude-ide-filter (proc str)
  (setq *claude-ide-pending-output* (concat *claude-ide-pending-output* str))
  (let ((pos (position #\LFD *claude-ide-pending-output*)))
    (loop
      (unless pos (return))
      (let ((line (string-right-trim (list (code-char 13))
                                     (subseq *claude-ide-pending-output* 0 pos))))
        (setq *claude-ide-pending-output*
              (subseq *claude-ide-pending-output* (1+ pos)))
        (claude-ide-handle-line line))
      (setq pos (position #\LFD *claude-ide-pending-output*)))))

(defun claude-ide-handle-line (line)
  (cond ((zerop (length line)) nil)
        ((char= (char line 0) #\;)
         (claude-ide-log "~A" (subseq line 1)))
        ((char= (char line 0) #\()
         (handler-case
             (claude-ide-dispatch (read-from-string line))
           (error (c)
             (claude-ide-log "処理中にエラー: ~A" c)
             (message "Claude IDE: エラー ~A" c))))
        (t (claude-ide-log "~A" line))))

(defun claude-ide-dispatch (msg)
  (let ((args (cdr msg)))
    (case (car msg)
      (:ready
       (setq *claude-ide-port* (first args))
       (claude-ide-log "待ち受け開始 port=~D lock=~A" (first args) (second args))
       (message "Claude IDE: 準備完了 (port ~D)。claude で /ide を実行して xyzzy を選んでください"
                (first args)))
      (:connected
       (setq *claude-ide-last-selection* nil
             *claude-ide-selection-dirty* t)
       (message "Claude IDE: Claude Code が接続しました"))
      (:disconnected
       (message "Claude IDE: Claude Code との接続が切れました"))
      (:open-file (apply #'claude-ide-open-file args))
      (:open-diff (apply #'claude-ide-open-diff args))
      (:close-tab (claude-ide-close-tab (first args)))
      (:close-all-diffs (claude-ide-close-all-diffs (first args)))
      (t (claude-ide-log "不明なメッセージ: ~S" msg)))))

(defun claude-ide-sentinel (proc)
  (claude-ide-log "中継プログラムが終了しました")
  (when (eq proc *claude-ide-process*)
    (claude-ide-uninstall-hooks)
    (setq *claude-ide-process* nil
          *claude-ide-port* nil)
    (message "Claude IDE: 停止しました")))

;;; ---- 起動・停止 ----

(defun claude-ide-install-hooks ()
  (add-hook '*post-command-hook* 'claude-ide-post-command)
  (add-hook '*kill-xyzzy-hook* 'claude-ide-stop)
  (start-timer *claude-ide-selection-interval* 'claude-ide-timer))

(defun claude-ide-uninstall-hooks ()
  (delete-hook '*post-command-hook* 'claude-ide-post-command)
  (stop-timer 'claude-ide-timer))

(defun claude-ide-start (dir)
  "Claude Code との連携を始める"
  (interactive "DClaude workspace: " :default0 (default-directory))
  (when (claude-ide-running-p)
    (claude-ide-stop))
  (unless (file-exist-p *claude-ide-bridge-path*)
    (error "中継プログラムがありません: ~A" *claude-ide-bridge-path*))
  (let* ((ws (claude-ide-strip-trailing-slash (namestring dir)))
         (exe (map-slash-to-backslash (namestring *claude-ide-bridge-path*)))
         (cmd (format nil "\"~A\" --workspace \"~A\"" exe (map-slash-to-backslash ws)))
         (buf (get-buffer-create " *claude-ide-process*")))
    (setq *claude-ide-workspace* ws
          *claude-ide-pending-output* ""
          *claude-ide-port* nil
          *claude-ide-last-selection* nil)
    (claude-ide-log "起動: ~A" cmd)
    (setq *claude-ide-process*
          (make-process cmd
                        :output buf
                        :exec-directory ws
                        :incode *encoding-utf8n*
                        :outcode *encoding-utf8n*
                        :show :hide))
    (set-process-filter *claude-ide-process* 'claude-ide-filter)
    (set-process-sentinel *claude-ide-process* 'claude-ide-sentinel)
    (claude-ide-install-hooks)
    (message "Claude IDE: 起動中...")
    t))

(defun claude-ide-stop ()
  "Claude Code との連携を止める"
  (interactive)
  (claude-ide-uninstall-hooks)
  (when (claude-ide-running-p)
    (claude-ide-send '(("op" . "quit")))
    ;; lock ファイルを消して自分で終了するのを少し待つ
    (dotimes (i 10)
      (unless (claude-ide-running-p) (return))
      (sleep-for 0.1))
    (when (claude-ide-running-p)
      (kill-process *claude-ide-process*)))
  (setq *claude-ide-process* nil
        *claude-ide-port* nil)
  t)

(defun claude-ide-launch-claude ()
  "新しいコンソールで claude を起動する。起動した claude は自動で xyzzy に接続する"
  (interactive)
  (unless (and (claude-ide-running-p) *claude-ide-port*)
    (error "先に M-x claude-ide-start を実行してください"))
  (make-process (concat "cmd.exe /c start \"Claude Code\" cmd.exe /k "
                        *claude-ide-claude-command*)
                :environ (list (cons "CLAUDE_CODE_SSE_PORT"
                                     (format nil "~D" *claude-ide-port*))
                               (cons "ENABLE_IDE_INTEGRATION" "true"))
                :exec-directory *claude-ide-workspace*
                :output (get-buffer-create " *claude-ide-launch*")
                :show :hide)
  (message "Claude IDE: claude を起動しました"))

;;; ---- 選択範囲の共有 ----

(defun claude-ide-post-command ()
  (setq *claude-ide-selection-dirty* t))

;; POS の (行 . 桁) を 0 始まりで返す
(defun claude-ide-line-char (pos)
  (save-excursion
    (goto-char pos)
    (let ((line (1- (current-line-number))))
      (goto-bol)
      (cons line (- pos (point))))))

;; 選択範囲の (開始 . 終了) を返す。選択がなければ両方ともカーソル位置。
;; 標準の selection-start-end は選択を解除してしまい、タイマーから呼ぶと
;; ユーザーの選択が消えるので使わない。矩形選択はカーソル位置として扱う。
(defun claude-ide-selection-range ()
  (let ((type (and (pre-selection-p) (get-selection-type)))
        (a (point))
        (b (point)))
    (when (member type '(1 2))
      (setq a (selection-point)
            b (selection-mark))
      (when (eql type 1)                ; 行単位の選択は行頭にそろえる
        (save-excursion
          (goto-char a) (goto-virtual-bol) (setq a (point))
          (goto-char b) (goto-virtual-bol) (setq b (point)))))
    (cons (min a b) (max a b))))

(defun claude-ide-current-selection ()
  (let ((file (get-buffer-file-name (selected-buffer))))
    (when (claude-ide-in-workspace-p file)
      (let* ((range (claude-ide-selection-range))
             (start (car range))
             (end (cdr range)))
        (when (or (/= start end) *claude-ide-share-cursor*)
          (let ((text (if (= start end) ""
                        (buffer-substring start (min end (+ start *claude-ide-max-selection-chars*)))))
                (s (claude-ide-line-char start))
                (e (claude-ide-line-char end)))
            (list file text (car s) (cdr s) (car e) (cdr e))))))))

(defun claude-ide-timer ()
  (when (and *claude-ide-selection-dirty* (claude-ide-running-p))
    (setq *claude-ide-selection-dirty* nil)
    (handler-case
        (let ((sel (claude-ide-current-selection)))
          (when (and sel (not (equal sel *claude-ide-last-selection*)))
            (setq *claude-ide-last-selection* sel)
            (claude-ide-send
             (list (cons "op" "selection")
                   (cons "filePath" (map-slash-to-backslash (nth 0 sel)))
                   (cons "text" (nth 1 sel))
                   (cons "startLine" (nth 2 sel))
                   (cons "startChar" (nth 3 sel))
                   (cons "endLine" (nth 4 sel))
                   (cons "endChar" (nth 5 sel))))))
      (error (c) (claude-ide-log "選択範囲の送信でエラー: ~A" c)))))

(defun claude-ide-send-at-mention ()
  "選択範囲(なければ現在行)を @ファイル#行 として Claude の入力欄に入れる"
  (interactive)
  (unless (claude-ide-running-p)
    (error "Claude IDE が起動していません"))
  (let* ((file (get-buffer-file-name (selected-buffer)))
         (range (claude-ide-selection-range))
         (start (car range))
         (end (cdr range)))
    (unless file
      (error "~A はファイルに関連付いたバッファではありません。Claude に送りたいファイルのバッファに切り替えてから実行してください"
             (buffer-name (selected-buffer))))
    (let ((l1 (car (claude-ide-line-char start)))
          (l2 (car (claude-ide-line-char end))))
      (claude-ide-send (list (cons "op" "at")
                             (cons "filePath" (map-slash-to-backslash file))
                             (cons "lineStart" l1)
                             (cons "lineEnd" l2)))
      (message "Claude IDE: ~A の ~D-~D 行目を送りました"
               (file-namestring file) (1+ l1) (1+ l2)))))

;;; ---- Claude からの要求 ----

(defun claude-ide-open-file (path start end)
  (find-file (map-backslash-to-slash path))
  (when (and (integerp start) (> start 0))
    (goto-line start)
    (recenter))
  (message "Claude IDE: ~A を開きました" (file-namestring path)))

(defun claude-ide-make-diff-keymap ()
  (let ((km (make-sparse-keymap)))
    (define-key km '(#\C-c #\C-c) 'claude-ide-diff-accept)
    (define-key km '(#\C-c #\C-k) 'claude-ide-diff-reject)
    km))

(defun claude-ide-color-diff ()
  (save-excursion
    (goto-char (point-min))
    (loop
      (let ((bol (point))
            (attr (cond ((looking-at "\\+\\+\\+ \\|--- ") nil)
                        ((looking-at "\\+") '(:background 9))
                        ((looking-at "-") '(:background 11))
                        ((looking-at "@@") '(:foreground 4)))))
        (goto-eol)
        (when (and attr (/= bol (point)))
          (apply #'set-text-attribute bol (point) 'claude-diff attr))
        (unless (forward-line 1) (return))))))

(defun claude-ide-open-diff (id old-path new-path tab contents diff-text)
  (let ((winconf (current-window-configuration))
        (dbuf (get-buffer-create (format nil "*Claude Diff: ~A*" tab)))
        (pbuf (get-buffer-create (format nil "*Claude Proposal: ~A*" tab)))
        (km (claude-ide-make-diff-keymap)))
    ;; 差分バッファ (読み取り専用)
    (save-excursion
      (set-buffer dbuf)
      (setq buffer-read-only nil)
      (erase-buffer dbuf)
      (insert "Claude の変更案: " (file-namestring new-path)
              "    C-c C-c: 採用 / C-c C-k: 却下  (下の提案バッファは編集できます)\n\n")
      (insert diff-text)
      (claude-ide-color-diff)
      (goto-char (point-min))
      (set-buffer-modified-p nil)
      (setq buffer-read-only t)
      (use-keymap km)
      (setq claude-ide-diff-partner pbuf))
    ;; 提案バッファ (編集可)
    (save-excursion
      (set-buffer pbuf)
      (setq buffer-read-only nil)
      (erase-buffer pbuf)
      (insert contents)
      (goto-char (point-min))
      (set-buffer-modified-p nil)
      (use-keymap km)
      (setq claude-ide-diff-id id
            claude-ide-diff-tab tab
            claude-ide-diff-partner dbuf
            claude-ide-diff-winconf winconf))
    (delete-other-windows)
    (switch-to-buffer dbuf)
    (split-window)
    (other-window 1)
    (switch-to-buffer pbuf)
    (other-window 1)
    (message "Claude IDE: 変更案 ~A  C-c C-c: 採用 / C-c C-k: 却下" (file-namestring new-path))))

;; 現在のバッファに対応する提案バッファを返す
(defun claude-ide-proposal-buffer ()
  (let ((b (selected-buffer)))
    (cond ((buffer-local-value b 'claude-ide-diff-id) b)
          ((let ((p (buffer-local-value b 'claude-ide-diff-partner)))
             (and p (not (deleted-buffer-p p))
                  (buffer-local-value p 'claude-ide-diff-id)
                  p))))))

(defun claude-ide-close-diff (pbuf &optional (restore t))
  (let ((dbuf (buffer-local-value pbuf 'claude-ide-diff-partner))
        (winconf (buffer-local-value pbuf 'claude-ide-diff-winconf)))
    (dolist (b (list dbuf pbuf))
      (when (and b (not (deleted-buffer-p b)))
        (set-buffer-modified-p nil b)
        (delete-buffer b)))
    (when (and restore winconf)
      (handler-case (set-window-configuration winconf)
        (error (c) nil)))))

(defun claude-ide-diff-accept ()
  "Claude の変更案を採用する (提案バッファの内容が Claude に返る)"
  (interactive)
  (let ((pbuf (claude-ide-proposal-buffer)))
    (unless pbuf (error "Claude の差分バッファではありません"))
    (let ((id (buffer-local-value pbuf 'claude-ide-diff-id))
          (text (save-excursion
                  (set-buffer pbuf)
                  (buffer-substring (point-min) (point-max)))))
      (claude-ide-send (list (cons "op" "result")
                             (cons "id" id)
                             (cons "content" (list :array "FILE_SAVED" text))))
      (claude-ide-close-diff pbuf)
      (message "Claude IDE: 変更を採用しました"))))

(defun claude-ide-diff-reject ()
  "Claude の変更案を却下する"
  (interactive)
  (let ((pbuf (claude-ide-proposal-buffer)))
    (unless pbuf (error "Claude の差分バッファではありません"))
    (claude-ide-send (list (cons "op" "result")
                           (cons "id" (buffer-local-value pbuf 'claude-ide-diff-id))
                           (cons "content" (list :array "DIFF_REJECTED"
                                                 (buffer-local-value pbuf 'claude-ide-diff-tab)))))
    (claude-ide-close-diff pbuf)
    (message "Claude IDE: 変更を却下しました")))

(defun claude-ide-proposal-buffers ()
  (let ((r nil))
    (dolist (b (buffer-list))
      (when (buffer-local-value b 'claude-ide-diff-id)
        (push b r)))
    r))

(defun claude-ide-close-tab (tab)
  (dolist (b (claude-ide-proposal-buffers))
    (when (equal (buffer-local-value b 'claude-ide-diff-tab) tab)
      (claude-ide-close-diff b))))

(defun claude-ide-close-all-diffs (id)
  (let ((bufs (claude-ide-proposal-buffers)))
    (dolist (b bufs)
      (claude-ide-close-diff b))
    (claude-ide-send (list (cons "op" "result")
                           (cons "id" id)
                           (cons "content" (list :array (format nil "CLOSED_~D_DIFF_TABS" (length bufs))))))))
