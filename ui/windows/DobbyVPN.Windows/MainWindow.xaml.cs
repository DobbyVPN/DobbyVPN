using System.Globalization;
using System.Reflection;
using System.Resources;
using System.IO;
using System.Diagnostics;
using Windows.ApplicationModel.DataTransfer;
using System.Collections.Generic;
using System.Runtime.InteropServices;
using System.Text.Json;
using System.Text.Json.Serialization;
using Microsoft.UI.Text;
using Microsoft.UI.Windowing;
using Microsoft.UI.Xaml.Automation;
using Microsoft.UI.Xaml.Automation.Peers;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Documents;
using Microsoft.UI.Xaml.Input;
using Microsoft.UI.Xaml.Media;
using Microsoft.Windows.Storage.Pickers;
using Windows.Graphics;

namespace DobbyVPN.Windows;

public sealed partial class MainWindow : Window
{
    private static readonly ResourceManager SubscriptionStrings =
        new("DobbyVPN.Windows.SubscriptionStrings", typeof(MainWindow).Assembly);
    private readonly PeriodicTimer _pollTimer = new(TimeSpan.FromMilliseconds(750));
    private readonly WindowLifetime _lifetime = new();
    private readonly long _loadClockOrigin = Stopwatch.GetTimestamp();
    private readonly SubscriptionLoadState _subscriptionLoad = new();
    private Snapshot? _snapshot;
    private string? _feedbackSessionId;
    private bool _updatingSource;
    private string _sourceText = "";
    private bool _windowActive;
    // TextBox may report a programmatic Text assignment after SetSourceText returns.
    private string? _programmaticSourceText;
    private bool _busy;
    private bool _stopInFlight;
    private TaskCompletionSource<bool>? _snapshotApplied;
    private string? _acceptedInThisWindow;
    private string? _renderedSource;
    private bool _sourceInitialized;
    private long _acceptedSequence;
    private string _trayKey = "";
    private string _status = "";
    private readonly WindowErrorState _errors = new();
    private readonly AutoConnectFailureNotice _autoFailure = new();
    private string _autoFailureShareError = "";
    private string _importError = "";
    // An import link waits here until the user confirms that it may replace the saved subscription.
    private string? _pendingImport;
    private ContentDialog? _importDialog;
    private bool _importWaitsForLoad;
    private string _logsError = "";
    private string _exportError = "";
    private AutoConnectFailureNotice.UploadOwner? _exportErrorOwner;
    private string _clearLogsError = "";
    private readonly HashSet<string> _dismissedErrors = [];
    private string _lastObservedErrorDetail = "";
    private string? _renderedErrorDetail;
    private int _errorDetailParagraphCount;
    private string _errorDetailOriginal = "";
    private string _activeFailureOriginal = "";
    private readonly global::Windows.UI.ViewManagement.UISettings _uiSettings = new();
    private readonly Microsoft.UI.Dispatching.DispatcherQueueTimer _failureLayoutTimer;
    private FailureLayoutMeasurement? _lastFailureLayout;
    private string _lastSourceError = "";
    private bool _canPaste;
    private string _loadError = "";
    private bool _loadErrorInline;
    private string? _feedbackEditorText;
    private string _restoredLoad = "";
    private CancellationTokenSource? _debounce;
    private readonly LogViewport _logs;
    private global::Windows.Foundation.IAsyncInfo? _savePickerOperation;
    private bool _allowFinalClose;
    private bool _shutdownDrainCompleted;
    private readonly string _version;
    private readonly string _commit;
    private readonly NativeDiagnostics _diagnostics = NativeDiagnostics.Current;
    private readonly DesktopControlClient _control = new(NativeDiagnostics.Current);
    private bool _exportingLogs;
    private CancellationTokenSource? _logUploadCancellation;

    public MainWindow()
    {
        InitializeComponent();
        SavedProfilesMeasure.Text = SubscriptionStrings.GetString("SavedProfiles")!;
        AutomationProperties.SetName(SavedProfilesButton, SavedProfilesMeasure.Text);
        try
        {
            // Local builds publish beside the EXE. The installer keeps the icon in the sibling app directory.
            var icon = Path.Combine(AppContext.BaseDirectory, "app.ico");
            if (!File.Exists(icon)) icon = Path.GetFullPath("../app/app.ico", AppContext.BaseDirectory);
            AppWindow.SetIcon(icon);
        }
        catch (Exception error)
        {
            // An unavailable or damaged icon must not prevent activation.
            _diagnostics.Record(error.GetType().Name, "window.icon");
        }
        InitializeSubscriptionRefresh();
        _failureLayoutTimer = DispatcherQueue.CreateTimer();
        _failureLayoutTimer.Interval = TimeSpan.FromSeconds(1);
        _failureLayoutTimer.IsRepeating = false;
        _failureLayoutTimer.Tick += (_, _) => RecordActiveFailureLayout();
        _logs = new LogViewport(LogsScroll, LogEntries, LogsMenu, Root.Resources, _diagnostics);
        CleanupLogUploads();
        SizeWindow();
        FocusSink.LostFocus += (_, _) => FocusSink.IsTabStop = false;
        Root.Loaded += (_, _) =>
        {
            Root.XamlRoot.Changed -= OnXamlRootChanged;
            Root.XamlRoot.Changed += OnXamlRootChanged;
            if (ErrorShown) KeepFocusInError();
            else ClearFocus();
        };
        Root.LayoutUpdated += (_, _) =>
        {
            ConstrainActiveFailureDetails();
            SizeTray();
            ScheduleActiveFailureLayoutDiagnostic();
        };
        SourceEditor.KeyDown += (_, args) =>
        {
            if (args.Key == global::Windows.System.VirtualKey.Enter) ClearFocus();
        };
        var assembly = Assembly.GetExecutingAssembly();
        _version = assembly.GetName().Version?.ToString(3) ?? "Unknown";
        var commit = assembly.GetCustomAttributes<AssemblyMetadataAttribute>()
            .FirstOrDefault(item => item.Key == "DobbySourceCommit")?.Value;
        _commit = commit ?? "N/A";
        VersionText.Text = VersionLine;
        SourceEditor.TextChanged += (_, _) =>
        {
            if (_lifetime.IsClosing || _updatingSource || SourceEditor.Text == _programmaticSourceText) return;
            _programmaticSourceText = null;
            _sourceText = SourceEditor.Text;
            RenderSourceEditor();
            SourceChanged();
        };
        SourceEditor.GotFocus += (_, _) => RenderSourceEditor();
        SourceEditor.LostFocus += (_, _) => RenderSourceEditor();
        AppWindow.Closing += MainWindow_Closing;
        Closed += MainWindow_Closed;
        Clipboard.ContentChanged += ClipboardChanged;
        Activated += MainWindow_Activated;
        RecordAppStarted();
        LogsScroll.Loaded += LogsScroll_Loaded;
        LogsScroll.Unloaded += LogsScroll_Unloaded;
        if (LogsScroll.IsLoaded) AttachLogs();
        Render();
        StartWindowWork(PollSnapshotsAsync);
        StartWindowWork(RefreshSnapshotAsync);
    }

    private void MainWindow_Activated(object sender, WindowActivatedEventArgs args)
    {
        if (_lifetime.IsClosing) return;
        _windowActive = args.WindowActivationState != WindowActivationState.Deactivated;
        if (!_windowActive) ClearFocus();
        RenderSourceEditor();
        AnnouncePendingUpload();
        AnnounceSubscriptionNotice();
        EnqueueUiCallback(RefreshClipboard);
    }

    private void MainWindow_Closing(AppWindow sender, AppWindowClosingEventArgs args)
    {
        if (_allowFinalClose) return;
        if (_shutdownDrainCompleted)
        {
            // If the dispatcher rejected the programmatic close request, a
            // later user/system close may safely complete the already-drained
            // shutdown instead of leaving the window permanently inert.
            args.Cancel = true;
            Program.FinalClose(this, () => { _allowFinalClose = true; Close(); });
            return;
        }
        args.Cancel = true;
        if (!_lifetime.BeginClosing()) return;
        SetSourceEditorText(SubscriptionSourcePresentation.Mask(_sourceText));
        _failureLayoutTimer.Stop();
        ResetCopy(UploadCopy);
        ResetCopy(UploadErrorCopy);
        _diagnostics.RecordInfo("window.close-requested", "The Windows frontend began draining before close", new
        {
            process_id = Environment.ProcessId,
            pending_work = "draining",
        });
        _logs.Detach();
        _pollTimer.Dispose();
        Clipboard.ContentChanged -= ClipboardChanged;
        Activated -= MainWindow_Activated;
        _ = CompleteShutdownBeforeCloseAsync();
    }

    private async Task CompleteShutdownBeforeCloseAsync()
    {
        try
        {
            await _lifetime.DrainBeforeCloseAsync(
                CancelPendingModalOperations,
                () =>
                {
                    _diagnostics.RecordInfo("window.shutdown-drained", "The Windows frontend drained its asynchronous work", new
                    {
                        process_id = Environment.ProcessId,
                    });
                },
                error => _diagnostics.Record(error.ToString(), "window.shutdown.failure"),
                RequestFinalCloseAsync);
        }
        catch (Exception error)
        {
            _diagnostics.Record(error.ToString(), "window.shutdown.failure");
        }
    }

    private Task RequestFinalCloseAsync()
    {
        var completion = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
        _shutdownDrainCompleted = true;
        void CloseAfterDrain()
        {
            try
            {
                Program.FinalClose(this, () => { _allowFinalClose = true; Close(); });
                completion.TrySetResult(true);
            }
            catch (Exception error) { completion.TrySetException(error); }
        }

        if (DispatcherQueue.HasThreadAccess)
        {
            CloseAfterDrain();
        }
        else if (!DispatcherQueue.TryEnqueue(CloseAfterDrain))
        {
            completion.TrySetException(new InvalidOperationException(
                "The Windows dispatcher rejected the final close request after shutdown drain."));
        }
        return completion.Task;
    }

    private void MainWindow_Closed(object sender, WindowEventArgs args)
    {
        _subscriptionExpiry.Clear();
        LogsScroll.Loaded -= LogsScroll_Loaded;
        LogsScroll.Unloaded -= LogsScroll_Unloaded;
        _logs.Detach();
        AppWindow.Closing -= MainWindow_Closing;
        _debounce?.Dispose();
        _debounce = null;
        _diagnostics.RecordInfo("window.closed", "The Windows frontend window entered its closed state", new
        {
            process_id = Environment.ProcessId,
        });
    }

    private void CancelPendingModalOperations()
    {
        var pickerOperation = _savePickerOperation;
        if (pickerOperation is null) return;
        RecordSavePickerOperationState("before-cancel", pickerOperation);
        try
        {
            pickerOperation.Cancel();
            RecordSavePickerOperationState("after-cancel", pickerOperation);
        }
        catch (Exception error) { _diagnostics.Record(error.ToString(), "window.save-picker.cancel.failure"); }
    }

    private void RecordSavePickerOperationState(string phase, global::Windows.Foundation.IAsyncInfo operation)
    {
        try
        {
            _diagnostics.RecordInfo("window.file-picker-operation-state", "Observed the system file picker operation", new
            {
                process_id = Environment.ProcessId,
                phase,
                operation_id = operation.Id,
                status = operation.Status.ToString(),
                error_code = operation.ErrorCode?.ToString(),
            });
        }
        catch (Exception error) { _diagnostics.Record(error.ToString(), "window.save-picker.state.failure"); }
    }

    private bool StartWindowWork(Func<CancellationToken, Task> operation) =>
        _lifetime.TryRun(operation, ReportWindowWorkFailure);

    private void ReportWindowWorkFailure(Exception error)
    {
        _diagnostics.Record(error.ToString(), "window.async.failure");
        EnqueueUiCallback(() =>
        {
            SetError(error.ToString(), "Could not complete the request. Check your configuration and logs.");
            Render();
        });
    }

    private bool EnqueueUiCallback(Action callback)
    {
        if (_lifetime.IsClosing) return false;
        return DispatcherQueue.TryEnqueue(() => _lifetime.TryRunCallback(callback));
    }

    internal bool TryAcceptActivation(Action accept) => _lifetime.TryRunCallback(() => { Activate(); accept(); });

    [DllImport("user32.dll")]
    private static extern uint GetDpiForWindow(IntPtr window);

    private double _minimumSizeScale;

    // The minimum size is in physical pixels, so it is recomputed when the window moves to a monitor with another DPI.
    private void ApplyMinimumSize(double scale)
    {
        if (scale == _minimumSizeScale || AppWindow.Presenter is not OverlappedPresenter presenter) return;
        _minimumSizeScale = scale;
        presenter.PreferredMinimumWidth = (int)(320 * scale);
        presenter.PreferredMinimumHeight = (int)(460 * scale);
    }

    private void OnXamlRootChanged(XamlRoot sender, XamlRootChangedEventArgs args) => ApplyMinimumSize(sender.RasterizationScale);

    private void SizeWindow()
    {
        var scale = GetDpiForWindow(WinRT.Interop.WindowNative.GetWindowHandle(this)) / 96.0;
        ApplyMinimumSize(scale);
        AppWindow.ResizeClient(new SizeInt32((int)(380 * scale), (int)(680 * scale)));
        var area = DisplayArea.GetFromWindowId(AppWindow.Id, DisplayAreaFallback.Primary).WorkArea;
        AppWindow.Move(new PointInt32(area.X + (area.Width - AppWindow.Size.Width) / 2, area.Y + (area.Height - AppWindow.Size.Height) / 2));
    }

    private void RecordAppStarted() =>
        _diagnostics.RecordInfo("app.started", "app started · " + VersionLine, new { version = _version, commit = _commit });

    private void ClearFocus()
    {
        FocusSink.IsTabStop = true;
        FocusSink.Focus(FocusState.Programmatic);
    }

    private void Root_Tapped(object sender, TappedRoutedEventArgs e)
    {
        if (!ReferenceEquals(FocusManager.GetFocusedElement(Root.XamlRoot), SourceEditor)) return;
        for (var element = e.OriginalSource as DependencyObject; element is not null; element = VisualTreeHelper.GetParent(element))
            if (element == SourceField) return;
        ClearFocus();
    }

    private async Task PollSnapshotsAsync(CancellationToken cancellationToken)
    {
        try
        {
            while (await _pollTimer.WaitForNextTickAsync(cancellationToken))
            {
                await RefreshSnapshotAsync(cancellationToken);
                if (cancellationToken.IsCancellationRequested) return;
                if (AppWindow.Presenter is OverlappedPresenter { State: OverlappedPresenterState.Minimized }) continue;
                await RefreshLogsAsync(cancellationToken);
            }
        }
        catch (OperationCanceledException) when (cancellationToken.IsCancellationRequested) { }
    }

    private async Task RefreshSnapshotAsync(CancellationToken cancellationToken)
    {
        if (_lifetime.IsClosing) return;
        if (_snapshotApplied is { } pendingSnapshot)
        {
            await pendingSnapshot.Task.WaitAsync(cancellationToken);
            return;
        }
        var snapshotApplied = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
        _snapshotApplied = snapshotApplied;
        var refreshVersion = _refreshVersion;
        try
        {
            var result = await ReadSnapshotAsync(cancellationToken);
            if (_lifetime.IsClosing) return;
            if (refreshVersion != _refreshVersion) return;
            var previous = _snapshot;
            var sessionReplaced = !string.IsNullOrEmpty(_feedbackSessionId) && result.SessionId != _feedbackSessionId;
            var rearmRejected = !_subscriptionLoad.IsLoading && _subscriptionLoad.SourceDirty &&
                _loadError.Length > 0 && ValidSubscription(_sourceText.Trim()) &&
                (sessionReplaced || !_subscriptionLoad.ReplacementRejected);
            var rearmInline = _loadErrorInline;
            if (result.SessionId == _feedbackSessionId &&
                result.Sequence < Math.Max(previous?.Sequence ?? 0, _acceptedSequence)) return;
            if (result.SessionId != _feedbackSessionId)
            {
                _acceptedSequence = 0;
                if (sessionReplaced)
                {
                    _errors.ClearConnectionAction();
                    _subscriptionLoad.InvalidateSessionFeedback();
                    if (_loadErrorInline) _loadError = "";
                    _loadErrorInline = false;
                }
            }
            var subscriptionNoticeWasVisible = SubscriptionNotice.Visibility == Visibility.Visible;
            var source = _sourceText.Trim();
            var confirmation = HasCurrentRefreshSource(source)
                ? _subscriptionLoad.ReconcileManualConfirmation(result, source, subscriptionNoticeWasVisible)
                : null;
            if (previous is not null)
            {
                result.ObserveSavedProfiles(previous);
                if (!SubscriptionRefresh.SameOwner(previous, result))
                    _manualRefresh?.Cancel();
                if (confirmation?.Verified != false && subscriptionNoticeWasVisible &&
                    (!SubscriptionRefresh.SameOwner(previous, result) ||
                     previous.Digest != result.Digest || previous.SourceUrl != result.SourceUrl))
                    HideSubscriptionNotice();
            }
            if (confirmation is { } receipt)
            {
                _acceptedSequence = result.Sequence;
                MarkSourceAccepted(source);
                if (receipt.Message is { } message) ShowSubscriptionNotice(message, true);
            }
            else if (!sessionReplaced && _subscriptionLoad.SourceDirty && previous is { Configured: true })
            {
                // Preserve the accepted inventory while the URL editor is dirty, but keep
                // active-selection and recovery fields from this fresh backend snapshot.
                result.RetainDisplayedInventory(previous);
            }
            _snapshot = result;
            TrackRecoveredAuto(_errors.ObserveConnection(result));
            _feedbackSessionId = result.SessionId;
            if (rearmRejected && _subscriptionLoad.RearmSettledRejection() && rearmInline)
            {
                _loadError = "The service session changed. Retry the subscription link to load it in this session.";
                _loadErrorInline = true;
            }
            SetUploadAvailable(result.CanUploadDisplayedInventory);
            _diagnostics.Record(result.LastFailure is null ? "" : $"{result.LastFailure.Message} ({result.LastFailure.Code})", "backend.failure");
            if (!_subscriptionLoad.SourceDirty && SourceEditor.FocusState == FocusState.Unfocused &&
                (!_sourceInitialized || string.Equals(NormalizeSource(_sourceText), _renderedSource, StringComparison.Ordinal)))
            {
                string sourceToDisplay;
                if (!string.IsNullOrEmpty(result.SourceUrl))
                {
                    sourceToDisplay = result.SourceUrl;
                    _acceptedInThisWindow = result.SourceUrl;
                }
                else
                {
                    sourceToDisplay = _acceptedInThisWindow ?? "";
                }
                SetSourceText(sourceToDisplay);
                _renderedSource = sourceToDisplay;
                _sourceInitialized = true;
            }
            // Session fencing cancels the old validation owner. Re-arm only invalid
            // retained text; valid accepted drafts must not become new Configure requests.
            if (sessionReplaced && _sourceText.Trim().Length > 0 && !ValidSubscription(_sourceText.Trim()))
            {
                _feedbackEditorText = null;
                SourceChanged();
            }
            // Report a backend error once, so Close keeps the popup closed between polls.
            if (_errors.RecoverSnapshot()) _lastSourceError = "";
            if (result.SourceError != _lastSourceError && result.SourceError.Length > 0) SetError(result.SourceError, result.SourceError, "source.failure");
            else if (result.SourceError.Length == 0) _diagnostics.Record("", "source.failure");
            _lastSourceError = result.SourceError;
            if (ReferenceEquals(_snapshotApplied, snapshotApplied)) _snapshotApplied = null;
            snapshotApplied.TrySetResult(true);
            var restoreKey = result.SessionId + "|" + _sourceText;
            if (result.ServiceRestorePending && (previous?.ServiceRestorePending != true || previous?.SessionId != result.SessionId))
                _diagnostics.RecordInfo("subscription.restore-pending", "Waiting for the service to restore its saved VPN session",
                    new { sessionId = result.SessionId });
            if (_subscriptionLoad.CanRestore(_sourceText, _acceptedInThisWindow, result.Configured, result.ServiceRestorePending)
                && _restoredLoad != restoreKey)
            {
                _restoredLoad = restoreKey;
                await SourceChangedAsync(SubscriptionInputKind.Restore, cancellationToken);
            }
            await LoadNextAsync(cancellationToken);
            if (_lifetime.IsClosing) return;
            Render();
        }
        catch (OperationCanceledException) when (cancellationToken.IsCancellationRequested)
        {
            // Window shutdown cancels the in-flight Snapshot request. Do not
            // report this expected lifecycle cancellation as a UI failure.
        }
        catch (Exception error) when (!_lifetime.IsClosing)
        {
            // The manual request owns recovery until its post-command read completes.
            if (refreshVersion != _refreshVersion || _manualRefresh is not null) return;
            _snapshot = null;
            snapshotApplied.TrySetResult(false);
            SetUploadAvailable(false);
            var failure = error is SessionProtocolMismatchException
                ? SnapshotFailure.ProtocolMismatch
                : SnapshotFailure.ServiceUnavailable;
            if (_errors.FailSnapshot(failure)) RecordError(error.ToString());
            Render();
        }
        finally
        {
            snapshotApplied.TrySetResult(false);
            if (ReferenceEquals(_snapshotApplied, snapshotApplied)) _snapshotApplied = null;
        }
    }

    private async Task<Snapshot> ReadSnapshotAsync(CancellationToken cancellationToken)
    {
        var sessionId = _snapshot?.SessionId ?? "";
        Snapshot snapshot;
        try
        {
            snapshot = await _control.CallAsync<Snapshot>("Snapshot", new { session_id = sessionId }, cancellationToken);
        }
        catch (BackendCommandException error) when (error.Code == "NOT_FOUND" && !string.IsNullOrEmpty(sessionId))
        {
            // The Go backend owns session state. A replacement backend has a
            // new session ID, so reattach through its owner-independent
            // Snapshot entry point and let it restore the saved configuration URL.
            snapshot = await _control.CallAsync<Snapshot>("Snapshot", new { session_id = "" }, cancellationToken);
        }
        // A service that predates the field has no value, which is also a mismatch.
        return snapshot;
    }

    private bool IsStopTarget(int? index)
    {
        if (_snapshot is not { } s) return false;
        if (s.PendingTarget is { } pending)
            return pending.Digest == s.Digest && (index is null ? pending.Mode == "AUTO_SELECT" : pending.Mode == "PROFILE_INDEX" && pending.Index == index);
        if (s.PrimaryAction != "STOP") return false;
        if (index is null) return s.ActiveMode == "AUTO_SELECT" && s.ActiveDigest == s.Digest;
        return s.ActiveDigest == s.Digest && (s.State == "CONNECTED" ? s.ActiveProfile?.Index == index : s.ActiveMode == "PROFILE_INDEX" && s.ActiveIndex == index);
    }

    private bool CanAct(int? index)
    {
        if (_snapshot is not { } s) return false;
        return _subscriptionLoad.CanAct(
            isStopTarget: IsStopTarget(index),
            stopInFlight: _stopInFlight,
            busy: _busy,
            hasLoadError: _loadError.Length > 0 && NormalizeSource(_sourceText) != s.SourceUrl,
            sequenceCurrent: s.Sequence >= _acceptedSequence,
            configured: s.Configured,
            canStartOrSwitch: s.PrimaryAction == "START" || s.CanSwitch);
    }

    private static bool CanRetryActive(Snapshot? snapshot) => snapshot is
        { State: "FAILED", VpnActive: true, CanRetry: true, PrimaryAction: "RETRY", CleanupComplete: false };

    private static bool HasUnfinishedActiveVpn(Snapshot? snapshot) =>
        snapshot is { VpnActive: true, CleanupComplete: false };

    private static bool CanStopActive(Snapshot? snapshot) =>
        snapshot?.PrimaryAction == "STOP" || HasUnfinishedActiveVpn(snapshot) ||
        snapshot?.HasUnacknowledgedTerminalFailure == true;

    private bool ShowActiveFailure => _errors.ConnectionAction.Length > 0 ||
        _snapshot is { LastFailure: not null, FailureAcknowledged: false } ||
        HasUnfinishedActiveVpn(_snapshot) && _snapshot?.State == "FAILED";

    private bool ShowSeparateStop => (HasUnfinishedActiveVpn(_snapshot) ||
        _snapshot?.HasUnacknowledgedTerminalFailure == true) && _snapshot?.PrimaryAction != "STOP";

    private string ActionTitle(int? index) => IsStopTarget(index)
        ? (_snapshot?.State == "CONNECTED" && _snapshot.PendingTarget is null ? "Connected" : "Stop")
        : (index is null ? "Auto connect" : _snapshot is { State: "CONNECTED", PendingTarget: null } ? "Switch" : "Connect");

    private bool Busy => _busy || _stopInFlight;
    private bool Connected => _snapshot is { PrimaryAction: "STOP" } active && active.State != "FAILED";

    private string Status
    {
        get
        {
            if (_errors.ConnectionAction.Length > 0 || _errors.Operation.Length > 0 || _errors.SnapshotFailed) return "Error";
            if (_snapshot is not { } s) return "Disconnected";
            if (s.Recovering) return "Reconnecting";
            return s.State switch
            {
                "CONNECTED" => "Connected",
                "PROBING" or "PREPARING" => "Connecting",
                "STOPPING" => "Stopping",
                "FAILED" => "Failed",
                _ => "Disconnected"
            };
        }
    }

    private string? SessionStatus => _snapshot?.SessionStatus;

    private string? ProfileStatus(int index) => _snapshot?.ProfileStatus(index);

    private string MainTitle
    {
        get
        {
            if (CanRetryActive(_snapshot)) return "Retry";
            if (_snapshot is { PrimaryAction: "STOP" } stop)
                return (stop.State is "CONNECTED" or "STOPPING") && stop.PendingTarget is null ? "Disconnect" : "Stop";
            if (!Connected) return Busy ? "Connecting…" : "Auto connect";
            return _snapshot!.PendingTarget is null ? "Disconnect" : "Connecting…";
        }
    }

    private bool MainEnabled => _snapshot?.PrimaryAction == "STOP" || CanRetryActive(_snapshot)
        ? !Busy
        : CanAct(null);

    private Task MainActionAsync(CancellationToken cancellationToken)
    {
        if (CanRetryActive(_snapshot)) return RetryActiveAsync(cancellationToken);
        return _snapshot?.PrimaryAction == "STOP"
            ? PerformActionAsync(null, true, cancellationToken)
            : PerformActionAsync(null, false, cancellationToken);
    }

    private string ProfileTitle(int index)
    {
        var title = ActionTitle(index);
        return ProfileStatus(index) == "connecting" || title == "Stop" ? "Connecting…" : title;
    }

    private Profile? Orphan => _snapshot?.Orphan;

    private static string ProfileName(Profile profile) =>
        profile.Description.Length == 0 ? $"Profile {profile.Index + 1}" : profile.Description;

    private static string? ProtocolName(string value) => value switch
    {
        "" => null,
        "OUTLINE" => "Outline",
        "XRAY" => "Xray",
        "TRUST_TUNNEL" => "TrustTunnel",
        "MIERU" => "Mieru",
        _ => value
    };

    private static bool IsOn(string? status) => status is "connected" or "reconnecting";

    private Brush Palette(string name) => (Brush)Root.Resources[name];

    private void Render()
    {
        if (_lifetime.IsClosing) return;
        RenderSourceField();
        RenderSavedProfilesBadge();
        RenderMainButton();
        RenderTray();
        RenderError();
        AnnounceSubscriptionNotice();
    }

    private void RenderSavedProfilesBadge()
    {
        var visible = _snapshot is { Configured: true, SavedProfilesVisible: true, Profiles.Length: > 0 } &&
            !string.IsNullOrEmpty(_snapshot.OfflineAcceptedAt) && _sourceText.Trim() == _snapshot.SourceUrl;
        var wasVisible = SavedProfilesButton.Visibility == Visibility.Visible;
        if (visible == wasVisible) return;
        if (visible)
        {
            AutomationProperties.SetHelpText(SavedProfilesButton, SubscriptionStrings.GetString("LastUpdated")!);
        }
        else
        {
            SavedProfilesFlyout.Hide();
        }
        SavedProfilesButton.Visibility = visible ? Visibility.Visible : Visibility.Collapsed;
        if (visible && CanAnnounceUpload)
        {
            var peer = FrameworkElementAutomationPeer.CreatePeerForElement(SavedProfilesButton);
            peer?.RaiseAutomationEvent(AutomationEvents.LiveRegionChanged);
        }
    }

    private void SubscriptionTextMeasure_SizeChanged(object sender, SizeChangedEventArgs args)
    {
        var captionHeight = SavedProfilesMeasure.ActualHeight;
        var editorHeight = SubscriptionEditorMeasure.ActualHeight;
        var outset = Math.Floor(captionHeight / 2);
        // Keep the text at its native size. The Canvas badge is out of flow;
        // the font-based clearance is shared by the visible and hidden states.
        Canvas.SetTop(SavedProfilesButton, -outset);
        SubscriptionOutline.Margin = new Thickness(0, Math.Max(0, outset + 1 - 6), 0, 0);
        SourceField.MinHeight = Math.Max(33, Math.Ceiling(captionHeight + editorHeight + 12));
    }

    private void SavedProfilesFlyout_Opening(object sender, object args)
    {
        SavedProfilesTitle.Text = SubscriptionStrings.GetString("LastUpdated")!;
        SavedProfilesDate.Text = DateTimeOffset.TryParse(_snapshot?.OfflineAcceptedAt, CultureInfo.InvariantCulture,
            DateTimeStyles.None, out var updated)
            ? updated.ToLocalTime().ToString("g", CultureInfo.CurrentCulture)
            : SubscriptionStrings.GetString("LastUpdatedUnavailable")!;
    }

    private void RenderSourceField()
    {
        var loading = _subscriptionLoad.IsLoading;
        var showPaste = _sourceText.Length == 0 && !loading && _canPaste;
        var manual = _subscriptionLoad.IsRefreshing && _manualRefresh is { IsCancellationRequested: false };
        var showRefresh = manual ? SubscriptionRefresh.Disconnected(_snapshot) : !loading && CanRefreshSubscription;
        RefreshSubscriptionButton.Visibility = showRefresh ? Visibility.Visible : Visibility.Collapsed;
        RefreshSubscriptionButton.IsEnabled = showRefresh && !manual;
        LoadingText.Visibility = loading && !_subscriptionLoad.IsRefreshing ? Visibility.Visible : Visibility.Collapsed;
        PasteButton.Visibility = showPaste ? Visibility.Visible : Visibility.Collapsed;
        SourceField.Padding = new Thickness(9, 0, showPaste || showRefresh ? 3.75 : 9, 0);
    }

    private void RenderMainButton()
    {
        var title = MainTitle;
        var enabled = MainEnabled;
        var idle = title == "Auto connect";
        var filled = enabled && idle;
        var outlined = enabled || !idle;
        ConnectionButton.Content = title;
        AutomationProperties.SetName(ConnectionButton, title);
        ConnectionButton.IsEnabled = enabled;
        ConnectionButton.Background = Palette(filled ? "Ink" : "Clear");
        ConnectionButton.Foreground = Palette(filled ? "Surface" : outlined ? "Ink" : "Muted");
        ConnectionButton.BorderBrush = Palette(outlined ? "Ink" : "Rule");
        ConnectionButton.BorderThickness = new Thickness(filled ? 0 : outlined ? 2 : 1.5);

        var publicIP = _snapshot?.PublicIP;
        PublicIPPanel.Visibility = publicIP is null ? Visibility.Collapsed : Visibility.Visible;
        if (publicIP is not null)
        {
            PublicIPBeforeText.Text = PublicIPDisplay(publicIP.Before);
            PublicIPAfterText.Text = PublicIPDisplay(publicIP.After);
            AutomationProperties.SetName(PublicIPBeforeText, $"Before connection: {PublicIPSpoken(publicIP.Before)}");
            AutomationProperties.SetName(PublicIPAfterText, $"With VPN: {PublicIPSpoken(publicIP.After)}");
        }

        ActiveFailurePanel.Visibility = ShowActiveFailure ? Visibility.Visible : Visibility.Collapsed;
        var failure = _snapshot?.LastFailure;
        var activeFailure = _errors.ConnectionAction.Length > 0 ? _errors.ConnectionAction :
            failure is not null ? $"{failure.Message} ({failure.Code})" : "Connection failed.";
        if (_activeFailureOriginal != activeFailure)
        {
            _activeFailureOriginal = activeFailure;
            ActiveFailureText.Text = activeFailure;
            ActiveFailureViewport.ChangeView(null, 0, null, disableAnimation: true);
        }
        StopActiveButton.Visibility = ShowSeparateStop ? Visibility.Visible : Visibility.Collapsed;
        StopActiveButton.IsEnabled = !Busy;

        var status = Status;
        AutomationProperties.SetItemStatus(ConnectionButton, status);
        AutomationProperties.SetItemStatus(ErrorCard, status);
        if (status == _status) return;
        var announce = _status.Length > 0;
        var previousStatus = _status;
        _status = status;
        _diagnostics.RecordDebug("ui.frontend-state-rendered",
            $"frontend_state_rendered from={previousStatus} to={status} " +
            $"generation={_snapshot?.Generation} sequence={_snapshot?.Sequence}",
            new
            {
                from = previousStatus,
                to = status,
                generation = _snapshot?.Generation,
                sequence = _snapshot?.Sequence,
                snapshot_state = _snapshot?.State,
                session_id = _snapshot?.SessionId,
            });
        if (announce)
            FrameworkElementAutomationPeer.FromElement(ConnectionButton)?.RaiseNotificationEvent(
                AutomationNotificationKind.ActionCompleted, AutomationNotificationProcessing.MostRecent, status, "connection.status");
    }

    /// One side of the public-address line: the address, "…" while it is being
    /// measured, or "—" when it could not be measured or is not measured (for
    /// example while an automatic retry waits).
    private static string PublicIPDisplay(PublicIPMeasurement measurement) => measurement.State switch
    {
        "observed" => measurement.Value,
        "measuring" => "…",
        _ => "—",
    };

    /// The same side in words, for Narrator and UI Automation.
    private static string PublicIPSpoken(PublicIPMeasurement measurement) => measurement.State switch
    {
        "observed" => measurement.Value,
        "measuring" => "Measuring…",
        "unavailable" => "Unavailable",
        _ => "—",
    };

    private void RenderTray()
    {
        var current = _snapshot;
        var orphan = Orphan;
        var empty = (current?.Profiles.Length ?? 0) == 0 && orphan is null;
        var failed = empty && _loadError.Length > 0;
        LoadFailed.Visibility = failed ? Visibility.Visible : Visibility.Collapsed;
        LoadFailedReason.Text = ErrorDisplayText.ForDisplay(_loadError);
        LoadFailedRetry.Visibility = ValidSubscription(_sourceText.Trim()) ? Visibility.Visible : Visibility.Collapsed;
        EmptyState.Visibility = empty && !failed ? Visibility.Visible : Visibility.Collapsed;
        ProfilesScroll.Visibility = empty ? Visibility.Collapsed : Visibility.Visible;
        if (current is null) return;

        // Idle rows are keyed by inventory, not by a refresh attempt or its sequence.
        // Keep their identities and scroll position when only action availability changes.
        var idleRows = SubscriptionRefresh.Disconnected(current) && orphan is null;
        var trayKey = JsonSerializer.Serialize(new
        {
            current.SessionId,
            Sequence = idleRows ? 0 : current.Sequence,
            current.Generation,
            current.State,
            current.PrimaryAction,
            current.Recovering,
            current.VpnActive,
            current.NetworkGeneration,
            current.ActivationId,
            current.CanRetry,
            current.CleanupComplete,
            current.ActiveDigest,
            current.ActiveMode,
            current.ActiveIndex,
            Active = current.ActiveProfile?.Index,
            Pending = current.PendingTarget is { } pending ? $"{pending.Digest}:{pending.Mode}:{pending.Index}" : "",
            current.CanSwitch,
            current.FailureAcknowledged,
            current.FailureProfile,
            current.LastFailure,
            ActionState = idleRows ? null : new
            {
                _busy,
                _stopInFlight,
                _subscriptionLoad.SourceDirty,
                _subscriptionLoad.IsLoading,
                _subscriptionLoad.Revision,
                _loadError,
                _acceptedSequence,
            },
            current.Digest,
        });
        if (trayKey == _trayKey)
        {
            if (idleRows)
            {
                for (var i = 0; i < current.Profiles.Length; i++)
                    ((Button)ProfileList.Children[i]).IsEnabled = CanAct(current.Profiles[i].Index);
            }
            return;
        }
        _trayKey = trayKey;
        ProfileList.Children.Clear();
        if (orphan is not null)
        {
            var orphanConnected = current.State == "CONNECTED" && current.PendingTarget is null;
            ProfileList.Children.Add(CreateRow("profile.active", ProfileName(orphan),
                [ProtocolName(orphan.Protocol), SessionStatus,
                    SessionStatus == "failed" && current.LastFailure is { } orphanFailure ? $"{orphanFailure.Message} ({orphanFailure.Code})" : null,
                    "not in subscription"],
                IsOn(SessionStatus), orphanConnected ? "Connected" : MainTitle, MainEnabled && !orphanConnected, MainActionAsync));
        }
        foreach (var profile in current.Profiles)
        {
            var index = profile.Index;
            var status = ProfileStatus(index);
            var title = ProfileTitle(index);
            ProfileList.Children.Add(CreateRow(ProfileAutomationIds.Create(current.Digest, index, "action"), ProfileName(profile),
                [ProtocolName(profile.Protocol), status,
                    status == "failed" && current.LastFailure is { } rowFailure ? $"{rowFailure.Message} ({rowFailure.Code})" : null],
                IsOn(status), title, CanAct(index) && title != "Connected",
                token => PerformActionAsync(index, false, token)));
        }
    }

    private readonly record struct FailureLayoutMeasurement(
        long Generation, string State, int FailureCharacterCount,
        double AvailableHeight, double PanelHeight, double DetailHeight, double ViewportHeight, double ScrollableHeight,
        string StopAutomationId, bool StopIsSeparate, Visibility StopVisibility, bool StopEnabled, global::Windows.Foundation.Rect StopBounds,
        int WindowWidth, int WindowHeight, double ClientWidth, double ClientHeight, double Dpi, double TextScale);

    private void ScheduleActiveFailureLayoutDiagnostic()
    {
        if (_lifetime.IsClosing || !ShowActiveFailure)
        {
            _failureLayoutTimer.Stop();
            _lastFailureLayout = null;
            return;
        }
        if (Root.IsLoaded && !_failureLayoutTimer.IsRunning) _failureLayoutTimer.Start();
    }

    private void RecordActiveFailureLayout()
    {
        if (_lifetime.IsClosing || !ShowActiveFailure || Root.XamlRoot is not { } xamlRoot ||
            Root.ActualHeight <= 0 || _snapshot is not { } snapshot) return;
        static double Round(double value) => Math.Round(value, 1);
        var stop = StopActiveButton.Visibility == Visibility.Visible ? StopActiveButton :
            snapshot.PrimaryAction == "STOP" ? ConnectionButton : null;
        var bounds = new global::Windows.Foundation.Rect();
        if (stop is { IsLoaded: true, Visibility: Visibility.Visible })
        {
            var measured = stop.TransformToVisual(Root).TransformBounds(
                new global::Windows.Foundation.Rect(0, 0, stop.ActualWidth, stop.ActualHeight));
            bounds = new global::Windows.Foundation.Rect(
                Round(measured.X), Round(measured.Y), Round(measured.Width), Round(measured.Height));
        }
        var size = AppWindow.Size;
        var measurement = new FailureLayoutMeasurement(
            snapshot.Generation, snapshot.State, snapshot.LastFailure?.Message.Length ?? 0,
            Round(FailurePanelAvailableHeight), Round(ConnectionControlsPanel.ActualHeight),
            Round(ActiveFailureText.ActualHeight), Round(ActiveFailureViewport.ActualHeight),
            Round(ActiveFailureViewport.ScrollableHeight),
            stop is null ? "" : AutomationProperties.GetAutomationId(stop), stop == StopActiveButton,
            stop?.Visibility ?? Visibility.Collapsed, stop?.IsEnabled ?? false, bounds,
            size.Width, size.Height, Round(Root.ActualWidth), Round(Root.ActualHeight),
            Round(96 * xamlRoot.RasterizationScale), _uiSettings.TextScaleFactor);
        if (_lastFailureLayout == measurement) return;
        _lastFailureLayout = measurement;
        _diagnostics.RecordDebug("ui.connection.failure-layout", "Measured protected failure layout", new
        {
            generation = measurement.Generation,
            snapshot_state = measurement.State,
            failure_character_count = measurement.FailureCharacterCount,
            connection_panel_available_height = measurement.AvailableHeight,
            connection_panel_rendered_height = measurement.PanelHeight,
            error_detail_rendered_height = measurement.DetailHeight,
            error_detail_viewport_height = measurement.ViewportHeight,
            error_detail_scrollable_height = measurement.ScrollableHeight,
            stop_automation_id = measurement.StopAutomationId,
            stop_is_separate = measurement.StopIsSeparate,
            stop_visibility = measurement.StopVisibility.ToString(),
            stop_enabled = measurement.StopEnabled,
            stop_bounds = new { x = bounds.X, y = bounds.Y, width = bounds.Width, height = bounds.Height },
            window_width = measurement.WindowWidth,
            window_height = measurement.WindowHeight,
            client_width = measurement.ClientWidth,
            client_height = measurement.ClientHeight,
            dpi = measurement.Dpi,
            text_scale = measurement.TextScale,
        });
    }

    private Button CreateRow(string id, string name, string?[] details, bool on, string action, bool enabled, Func<CancellationToken, Task> click)
    {
        var detailText = string.Join(" · ", details.Where(value => !string.IsNullOrEmpty(value)));
        var labels = new StackPanel { VerticalAlignment = VerticalAlignment.Center };
        var description = new TextBlock
        {
            Text = name, FontSize = 14.45, FontWeight = FontWeights.Medium, Foreground = Palette("Ink"),
            TextWrapping = TextWrapping.Wrap, MaxLines = 2, TextTrimming = TextTrimming.CharacterEllipsis
        };
        var protocol = new TextBlock
        {
            Text = detailText, FontSize = 11.05, FontWeight = on ? FontWeights.SemiBold : FontWeights.Normal,
            Foreground = Palette(on ? "Ink" : "Muted"), TextWrapping = TextWrapping.NoWrap, TextTrimming = TextTrimming.CharacterEllipsis
        };
        var labelPrefix = id.EndsWith(".action", StringComparison.Ordinal) ? id[..^7] : id;
        AutomationProperties.SetAutomationId(description, labelPrefix + ".description");
        AutomationProperties.SetAutomationId(protocol, labelPrefix + ".protocol");
        labels.Children.Add(description);
        labels.Children.Add(protocol);
        var actionText = new TextBlock
        {
            Text = action, FontSize = 12.75, FontWeight = FontWeights.SemiBold, Foreground = Palette("Ink"),
            VerticalAlignment = VerticalAlignment.Center
        };
        var content = new Grid { ColumnSpacing = 9 };
        content.ColumnDefinitions.Add(new ColumnDefinition { Width = new GridLength(1, GridUnitType.Star) });
        content.ColumnDefinitions.Add(new ColumnDefinition { Width = GridLength.Auto });
        content.Children.Add(labels);
        Grid.SetColumn(actionText, 1);
        content.Children.Add(actionText);

        var inset = on ? 9 : 10.5;
        var row = new Button
        {
            Style = (Style)Root.Resources["PlainButton"],
            Content = content,
            HorizontalContentAlignment = HorizontalAlignment.Stretch,
            MinHeight = 42,
            Padding = new Thickness(inset, 6, inset, 6),
            CornerRadius = new CornerRadius(7.5),
            Background = Palette("Surface"),
            BorderBrush = Palette("Ink"),
            BorderThickness = new Thickness(on ? 3 : 1.5),
            IsEnabled = enabled,
        };
        AutomationProperties.SetAutomationId(row, id);
        AutomationProperties.SetName(row, action);
        AutomationProperties.SetItemStatus(row, string.Join(" · ", new[] { name, detailText }.Where(value => value.Length > 0)));
        row.Click += (_, _) =>
        {
            if (!ErrorShown) StartWindowWork(click);
        };
        return row;
    }

    private List<string> Errors
    {
        get
        {
            return new[] { _importError, _loadErrorInline ? "" : _loadError, _errors.Operation, _errors.Snapshot, _logsError, _clearLogsError, ShownExportError }
                .Where(text => text.Length > 0).Distinct().ToList();
        }
    }

    private string ShownError => Errors.FirstOrDefault(text => !_dismissedErrors.Contains(text)) ?? "";

    private bool ErrorShown => ErrorOverlay.Visibility == Visibility.Visible;
    private bool AutoFailureShown => AutoFailureContent.Visibility == Visibility.Visible && ErrorShown;

    private bool RetainsShareError(AutoConnectFailureNotice.UploadOwner owner) =>
        _autoFailure.RetainsLogFeedback(owner, _snapshot) || _autoFailure.RetainsConnectedFeedback(owner, _snapshot);

    private string ShownExportError => _exportErrorOwner is not { } owner || _snapshot is not null && RetainsShareError(owner)
        ? _exportError : "";

    private void SetExportError(string message, AutoConnectFailureNotice.UploadOwner? owner = null)
    {
        _exportError = message;
        _exportErrorOwner = owner;
    }

    private void ReconcileShareError()
    {
        if (_exportErrorOwner is { } export && !RetainsShareError(export)) SetExportError("");
        if (_shareErrorOwner is not { } owner) return;
        if (!RetainsShareError(owner))
            ClearAutoFailureShareError();
        else if (_snapshot is not null && _autoFailure.OpenUploadOwner is null)
        {
            SetExportError(_autoFailureShareError, owner);
            ClearAutoFailureShareError();
        }
    }

    /// <summary>Renders the current error, bounding detail text while keeping the original for Copy.</summary>
    private void RenderError()
    {
        _dismissedErrors.IntersectWith(Errors);
        var showAuto = _autoFailure.Update(_snapshot, !_lifetime.IsClosing && _pendingImport is null);
        AutoFailureContent.Visibility = showAuto ? Visibility.Visible : Visibility.Collapsed;
        GeneralErrorContent.Visibility = showAuto ? Visibility.Collapsed : Visibility.Visible;
        MainContent.IsEnabled = !showAuto;
        DiscardStaleAutoUploadFeedback();
        ReconcileShareError();
        AutomationProperties.SetAutomationId(ErrorCard, showAuto ? "auto.failure.dialog" : "error.dialog");
        if (showAuto)
        {
            AutomationProperties.SetName(ErrorCard, AutoFailureTitle.Text);
            ErrorOverlay.Visibility = Visibility.Visible;
            RenderAutoFailureLogUpload();
            RenderUploadFeedback();
            AnnouncePendingUpload();
            KeepFocusInError();
            return;
        }

        var detail = ShownError;
        var visible = detail.Length > 0;
        var observeDetail = visible && detail != _lastObservedErrorDetail;
        if (!visible) _lastObservedErrorDetail = "";
        var loadFailure = visible && detail == _loadError;
        ErrorTitle.Text = loadFailure ? "Couldn't load the subscription" : "Something went wrong";
        AutomationProperties.SetName(ErrorCard, ErrorTitle.Text);
        ErrorHint.Visibility = loadFailure ? Visibility.Visible : Visibility.Collapsed;
        RetryErrorButton.Visibility = loadFailure ? Visibility.Visible : Visibility.Collapsed;
        Grid.SetColumnSpan(CloseErrorButton, loadFailure ? 1 : 2);
        var displayDetail = visible ? ErrorDisplayText.ForDisplay(detail) : "";
        var textChanged = visible ? _renderedErrorDetail != displayDetail : _renderedErrorDetail is not null;
        if (textChanged)
        {
            var paragraphs = ErrorDisplayText.Paragraphs(displayDetail);
            ErrorDetail.Blocks.Clear();
            foreach (var line in paragraphs)
            {
                var paragraph = new Paragraph { Margin = new Thickness(0) };
                foreach (var text in ErrorDisplayText.Runs(line))
                    paragraph.Inlines.Add(new Run { Text = text });
                ErrorDetail.Blocks.Add(paragraph);
            }
            _renderedErrorDetail = visible ? displayDetail : null;
            _errorDetailParagraphCount = paragraphs.Count;
            ErrorDetailViewport.ChangeView(null, 0, null, disableAnimation: true);
            if (visible && detail.EnumerateRunes().Count() > ErrorDisplayText.Limit)
                _diagnostics.RecordDebug("ui.error.details.truncated",
                    $"error detail truncated for display: scalars={detail.EnumerateRunes().Count()} paragraphs={paragraphs.Count}",
                    new { paragraphs = paragraphs.Count, original_utf16_length = detail.Length });
        }
        else if (observeDetail)
        {
            _diagnostics.RecordDebug("ui.error.details.render-skipped",
                "error detail re-render skipped: unchanged",
                new { paragraphs = _errorDetailParagraphCount, original_utf16_length = detail.Length });
        }
        if (observeDetail) _lastObservedErrorDetail = detail;
        _errorDetailOriginal = detail;
        var shown = ErrorShown;
        ErrorOverlay.Visibility = visible ? Visibility.Visible : Visibility.Collapsed;
        RenderUploadFeedback();
        if (visible) KeepFocusInError();
        else
        {
            if (shown) ClearFocus();
            AnnouncePendingUpload();
            if (shown) AnnounceSubscriptionNotice();
        }
    }

    private void KeepFocusInError()
    {
        if (Root.XamlRoot is null) return;
        var auto = AutoFailureShown;
        var content = auto ? AutoFailureContent : GeneralErrorContent;
        for (var element = FocusManager.GetFocusedElement(Root.XamlRoot) as DependencyObject; element is not null; element = VisualTreeHelper.GetParent(element))
            if (element == content) return;
        var target = auto ? CloseAutoFailureButton :
            RetryErrorButton.Visibility == Visibility.Visible ? RetryErrorButton : CloseErrorButton;
        target.Focus(FocusState.Programmatic);
    }

    private void CloseError()
    {
        if (AutoFailureShown)
        {
            _autoFailure.Dismiss();
            ClearAutoFailureShareError();
            Render();
            return;
        }

        var detail = ShownError;
        if (detail.Length == 0) return;
        if (detail == _importError)
        {
            if (_errors.Operation == _importError) _errors.Operation = "";
            _importError = "";
        }
        else if (detail == ShownExportError) SetExportError("");
        else if (detail == _clearLogsError) _clearLogsError = "";
        else _dismissedErrors.Add(detail);
        Render();
    }

    private void CloseError_Click(object sender, RoutedEventArgs e) => CloseError();
    private void ErrorOverlay_Tapped(object sender, TappedRoutedEventArgs e) => CloseError();
    private void ErrorCard_Tapped(object sender, TappedRoutedEventArgs e) => e.Handled = true;
    private void ErrorOverlay_Loaded(object sender, RoutedEventArgs e) => ConstrainErrorCardHeight();
    private void ErrorOverlay_SizeChanged(object sender, SizeChangedEventArgs e) => ConstrainErrorCardHeight();

    /// <summary>Keeps the error card inside the overlay, preserving the 18 DIP margin above and below.</summary>
    private void ConstrainErrorCardHeight() =>
        ErrorCard.MaxHeight = Math.Max(0, ErrorOverlay.ActualHeight - 36);

    private void RetryError_Click(object sender, RoutedEventArgs e)
    {
        _dismissedErrors.Clear();
        SourceChanged(SubscriptionInputKind.Retry);
    }

    /// <summary>Copies the complete untruncated error detail that the dialog displays.</summary>
    private void CopyError_Click(object sender, RoutedEventArgs e)
    {
        var package = new DataPackage();
        package.SetText(_errorDetailOriginal);
        try { Clipboard.SetContent(package); }
        catch (Exception error) { RecordError(error.ToString()); }
    }

    private void CopyActiveFailure_Click(object sender, RoutedEventArgs e)
    {
        var package = new DataPackage();
        package.SetText(_activeFailureOriginal);
        try { Clipboard.SetContent(package); }
        catch (Exception error) { RecordError(error.ToString()); }
    }

    private void ConnectionButton_Click(object sender, RoutedEventArgs e)
    {
        if (!ErrorShown) StartWindowWork(MainActionAsync);
    }

    private void StopActive_Click(object sender, RoutedEventArgs e)
    {
        if (!ErrorShown) StartWindowWork(token => PerformActionAsync(null, true, token));
    }

    private async Task PerformActionAsync(int? index, bool forceStop, CancellationToken cancellationToken)
    {
        var actionMode = index is null ? "AUTO_SELECT" : "PROFILE_INDEX";
        _diagnostics.RecordDebug("ui.connection-action",
            $"connection_action mode={actionMode} index={index?.ToString() ?? "auto"} force_stop={forceStop} " +
            $"generation={_snapshot?.Generation} sequence={_snapshot?.Sequence} status={_status}",
            new
            {
                index,
                force_stop = forceStop,
                mode = actionMode,
                replace_current = true,
                generation = _snapshot?.Generation,
                sequence = _snapshot?.Sequence,
                status_before = _status,
            });
        if (_lifetime.IsClosing) return;
        if (_snapshot is not { } current) return;
        if (forceStop || IsStopTarget(index))
        {
            if (_stopInFlight || !CanStopActive(current)) return;
            _stopInFlight = true;
            _autoFailure.Reset();
            _errors.ClearConnectionAction();
            _errors.Operation = "";
            Render();
            try
            {
                await _control.CallAsync<JsonElement>("Stop", current.StopParameters(), cancellationToken);
            }
            catch (Exception error) when (!_lifetime.IsClosing)
            {
                _dismissedErrors.Remove(error.Message);
                SetError(error.ToString(), error.Message);
            }
            finally
            {
                _stopInFlight = false;
                if (!_lifetime.IsClosing)
                {
                    await RefreshSnapshotAsync(cancellationToken);
                    Render();
                }
            }
            return;
        }
        if (_busy || !CanAct(index)) return;
        _autoFailure.Reset();
        ClearAutoFailureShareError();
        var sourceRevision = _subscriptionLoad.Revision;
        _busy = true;
        _errors.ClearConnectionAction();
        _errors.Operation = "";
        Render();
        var start = new WindowErrorState.StartTarget(current, actionMode, index ?? 0, current.Digest);
        try
        {
            // Observations such as public IP advance sequence independently of
            // the rendered connection. Refresh it without retargeting the click.
            var latest = await ReadSnapshotAsync(cancellationToken);
            if (_lifetime.IsClosing || sourceRevision != _subscriptionLoad.Revision || !_subscriptionLoad.CanUseAcceptedInventory) return;
            current.RequireUnchangedConnection(latest);
            start = start with { Origin = latest };
            _errors.BeginStart(start);
            var accepted = await _control.CallAsync<JsonElement>("Start", new {
                session_id = current.SessionId, expected_sequence = latest.Sequence,
                mode = index is null ? "AUTO_SELECT" : "PROFILE_INDEX", index = index ?? 0,
                digest = current.Digest, replace_current = true
            }, cancellationToken);
            _errors.FinishStart();
            TrackAcceptedAuto(current, actionMode, accepted);
        }
        catch (Exception error) when (!_lifetime.IsClosing)
        {
            RecordError(error.ToString());
            TrackRecoveredAuto(_errors.FailStartAction(error, start, false, _feedbackSessionId, _snapshot));
        }
        finally
        {
            _busy = false;
            _dismissedErrors.Clear();
            if (!_lifetime.IsClosing)
            {
                await RefreshSnapshotAsync(cancellationToken);
                Render();
            }
        }
    }

    private async Task RetryActiveAsync(CancellationToken cancellationToken)
    {
        if (_lifetime.IsClosing || _busy || _snapshot is not { } origin || !CanRetryActive(origin)) return;
        _busy = true;
        _errors.ClearConnectionAction();
        _errors.Operation = "";
        Render();
        Snapshot? requested = null;
        try
        {
            // Read a current sequence without changing the URL inventory. A dirty editor or a
            // locally fenced older snapshot must not turn Retry into Configure or a replacement.
            var current = await ReadSnapshotAsync(cancellationToken);
            // Snapshot can reattach to another service or race a poll on this window.
            if (_lifetime.IsClosing || !CanRetryActive(current) || !origin.MatchesRetryTarget(current) ||
                !origin.MatchesRetryTarget(_snapshot)) return;
            requested = current;
            _errors.BeginStart(new(current, current.ActiveMode, current.ActiveIndex, current.ActiveDigest));
            var accepted = await _control.CallAsync<JsonElement>("Start", new
            {
                session_id = current.SessionId,
                expected_sequence = current.Sequence,
                mode = current.ActiveMode,
                index = current.ActiveIndex,
                digest = current.ActiveDigest,
            }, cancellationToken);
            _errors.FinishStart();
            TrackAcceptedAuto(current, current.ActiveMode, accepted);
        }
        catch (Exception error) when (!_lifetime.IsClosing)
        {
            RecordError(error.ToString());
            var target = requested ?? origin;
            TrackRecoveredAuto(_errors.FailStartAction(error, new(target, target.ActiveMode, target.ActiveIndex, target.ActiveDigest),
                requested is not null, _feedbackSessionId, _snapshot));
        }
        finally
        {
            _busy = false;
            _dismissedErrors.Clear();
            if (!_lifetime.IsClosing)
            {
                await RefreshSnapshotAsync(cancellationToken);
                Render();
            }
        }
    }

    private void TrackAcceptedAuto(Snapshot origin, string mode, JsonElement accepted)
    {
        if (mode == "AUTO_SELECT" && accepted.ValueKind == JsonValueKind.Object &&
            accepted.TryGetProperty("activation_id", out var field) && field.ValueKind == JsonValueKind.Number &&
            field.TryGetUInt64(out var activation) && activation > (origin.ActivationId ?? 0))
            _autoFailure.Track(origin.SessionId, activation);
    }

    private void TrackRecoveredAuto(Snapshot? exhausted)
    {
        if (exhausted?.ActivationId is not { } activation) return;
        _autoFailure.Track(exhausted.SessionId, activation);
        _autoFailure.Update(exhausted, false);
    }

    private static bool ValidSubscription(string source) => Uri.TryCreate(source, UriKind.Absolute, out var uri) && uri.Scheme == "https" && uri.Host.Length > 0;

    private void SourceChanged(SubscriptionInputKind kind = SubscriptionInputKind.Typed) =>
        StartWindowWork(token => SourceChangedAsync(kind, token));

    private async Task SourceChangedAsync(SubscriptionInputKind kind, CancellationToken cancellationToken)
    {
        if (_lifetime.IsClosing) return;
        var source = _sourceText.Trim();
        var valid = ValidSubscription(source);
        // Preserve the request's feedback ownership for trim-equivalent notifications,
        // including a settled rejection. Edit still drops superseded queued work.
        if (string.Equals(_feedbackEditorText?.Trim(), source, StringComparison.Ordinal) &&
            _subscriptionLoad.IsDuplicateTypedEdit(source, valid, kind))
        {
            _feedbackEditorText = _sourceText;
            _subscriptionLoad.Edit(source, valid, kind, LoadNow);
            Render();
            return;
        }
        var feedbackChanged = kind != SubscriptionInputKind.Typed ||
            !string.Equals(_feedbackEditorText, _sourceText, StringComparison.Ordinal);
        if (feedbackChanged)
        {
            _feedbackEditorText = _sourceText;
            _subscriptionLoad.ClearFeedbackForEdit(LoadNow);
            _loadError = "";
            _loadErrorInline = false;
            _debounce?.Cancel();
        }
        var feedbackRevision = _subscriptionLoad.FeedbackRevision;
        if (!feedbackChanged)
        {
            Render();
            return;
        }
        var edit = _subscriptionLoad.Edit(source, valid, kind, LoadNow);
        if (!edit.DuplicateSuppressed) _manualRefresh?.Cancel();
        var revision = edit.Revision;
        _diagnostics.RecordInfo(
            "subscription.source-edited",
            "Edited the subscription source",
            new
            {
                input_kind = kind.ToString(),
                revision,
                duplicate_suppressed = edit.DuplicateSuppressed,
                dropped_queued = edit.DroppedQueued,
                valid,
                session_id = _snapshot?.SessionId,
                sequence = _snapshot?.Sequence,
                source_dirty = _subscriptionLoad.SourceDirty,
                is_loading = _subscriptionLoad.IsLoading,
                source_initialized = _sourceInitialized,
                editor_focus_state = SourceEditor.FocusState.ToString(),
                busy = Busy
            });
        HideSubscriptionNotice();
        if (kind != SubscriptionInputKind.Typed) _errors.Operation = "";
        _importError = "";
        _debounce?.Cancel();
        // Each invocation disposes its own cancellation source in finally.
        var debounce = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
        _debounce = debounce;
        var cancellation = debounce.Token;
        Render();
        try
        {
            if (!valid)
            {
                if (source.Length == 0) return;
                if (kind == SubscriptionInputKind.Typed)
                {
                    // A timer can wake before the monotonic debounce deadline on Windows.
                    while (_subscriptionLoad.ValidationDelay(feedbackRevision, LoadNow) is var delay && delay > TimeSpan.Zero)
                        await Task.Delay(delay, cancellation);
                }
                cancellation.ThrowIfCancellationRequested();
                if (_lifetime.IsClosing || feedbackRevision != _subscriptionLoad.FeedbackRevision) return;
                if (kind != SubscriptionInputKind.Typed ||
                    _subscriptionLoad.PublishValidation(feedbackRevision, LoadNow))
                {
                    _loadError = "Enter an HTTPS subscription URL with a host";
                    _loadErrorInline = kind == SubscriptionInputKind.Typed;
                    Render();
                }
                return;
            }
            if (kind == SubscriptionInputKind.Typed)
                await Task.Delay(SubscriptionLoadState.DebounceMilliseconds, cancellation);
            cancellation.ThrowIfCancellationRequested();
            if (_lifetime.IsClosing || revision != _subscriptionLoad.Revision) return;
            await LoadNextAsync(cancellationToken);
        }
        catch (OperationCanceledException) { }
        finally
        {
            if (ReferenceEquals(_debounce, debounce)) _debounce = null;
            debounce.Dispose();
        }
    }

    private void ClipboardChanged(object? sender, object e) => EnqueueUiCallback(RefreshClipboard);
    private void RefreshClipboard()
    {
        if (_lifetime.IsClosing) return;
        try { _canPaste = Clipboard.GetContent().Contains(StandardDataFormats.Text); }
        catch (Exception error) { RecordError(error.ToString()); _canPaste = false; }
        RenderSourceField();
    }
    private void Paste_Click(object sender, RoutedEventArgs e) => StartWindowWork(PasteAsync);

    private async Task PasteAsync(CancellationToken cancellationToken)
    {
        if (_lifetime.IsClosing) return;
        ClearFocus();
        _dismissedErrors.Clear();
        _diagnostics.RecordInfo("subscription.paste-click", "Started handling a Paste button click", new { session_id = _snapshot?.SessionId });
        try
        {
            var pastedText = (await ReadClipboardTextAsync(cancellationToken)).Trim();
            if (cancellationToken.IsCancellationRequested) return;
            _diagnostics.RecordInfo("subscription.paste-clipboard-text-returned", "Clipboard text returned to the Paste handler", new { session_id = _snapshot?.SessionId, text_length = pastedText.Length });
            if (!ValidSubscription(pastedText)) throw new InvalidOperationException("Paste an HTTPS subscription URL with a host");
            ImportSubscription(pastedText, SubscriptionInputKind.Paste);
        }
        catch (Exception error) when (!_lifetime.IsClosing) { SetError(error.ToString(), error.Message); Render(); }
    }

    // A clipboard provider can withhold completion indefinitely. Cancelling
    // the WinRT operation alone would still wait for the provider to report
    // back, so the wait itself also ends as soon as the window starts closing.
    private static async Task<string> ReadClipboardTextAsync(CancellationToken cancellationToken)
    {
        var operation = Clipboard.GetContent().GetTextAsync();
        using var cancelOperation = cancellationToken.Register(() =>
        {
            try { operation.Cancel(); }
            catch (Exception) { /* already completed or closed; the wait below ends regardless */ }
        });
        return await operation.AsTask().WaitAsync(cancellationToken);
    }

    private void ImportSubscription(string source, SubscriptionInputKind kind)
    {
        if (!ValidSubscription(source)) throw new InvalidOperationException("Enter an HTTPS subscription URL with a host");
        if (_sourceText == source && (_subscriptionLoad.IsLoading || !_subscriptionLoad.SourceDirty && _snapshot?.Configured == true)) return;
        SetSourceText(source);
        SourceChanged(kind);
    }
    private long _importRevision;

    public void ImportLink(string value)
    {
        if (_lifetime.IsClosing) return;
        _diagnostics.RecordInfo("activation.import-link", "Received a URI for the main window", new { uri = value });
        Activate();
        var revision = ++_importRevision;
        StartWindowWork(async cancellationToken =>
        {
            try
            {
                _ = await ReadSnapshotAsync(cancellationToken);
                var parsed = await _control.CallAsync<ImportLinkResult>("ParseImportLink", new { link = value }, cancellationToken);
                if (_lifetime.IsClosing || revision != _importRevision || parsed.Kind != "import") return;
                _pendingImport = parsed.Source;
                ShowImportDialog();
            }
            catch (Exception error)
            {
                if (_lifetime.IsClosing || revision != _importRevision) return;
                SetError(error.ToString(),
                    error is SessionProtocolMismatchException ? SessionProtocol.RestartMessage : error.Message);
                _importError = _errors.Operation;
                Render();
            }
        });
    }

    private sealed record ImportLinkResult(
        [property: System.Text.Json.Serialization.JsonPropertyName("kind")] string Kind,
        [property: System.Text.Json.Serialization.JsonPropertyName("source")] string? Source);

    private static TextBlock ImportPrompt(string source) => new()
    {
        Text = $"{new Uri(source).Host}\n\n{source}\n\nThe saved subscription and the log upload address will be replaced.",
        TextWrapping = TextWrapping.Wrap,
        IsTextSelectionEnabled = true,
    };

    private async void ShowImportDialog()
    {
        if (_pendingImport is null || _lifetime.IsClosing) return;
        if (_importDialog is not null)
        {
            _importDialog.Content = ImportPrompt(_pendingImport);
            return;
        }
        if (Root.XamlRoot is null)
        {
            if (_importWaitsForLoad) return;
            _importWaitsForLoad = true;
            void OnRootLoaded(object sender, RoutedEventArgs args)
            {
                Root.Loaded -= OnRootLoaded;
                _importWaitsForLoad = false;
                ShowImportDialog();
            }
            Root.Loaded += OnRootLoaded;
            return;
        }
        try
        {
            _importDialog = new ContentDialog
            {
                XamlRoot = Root.XamlRoot,
                Style = (Style)Application.Current.Resources["DefaultContentDialogStyle"],
                Title = "Replace subscription?",
                Content = ImportPrompt(_pendingImport),
                PrimaryButtonText = "Replace",
                CloseButtonText = "Cancel",
                DefaultButton = ContentDialogButton.Close,
            };
            AutomationProperties.SetAutomationId(_importDialog, "import.confirm");
            var result = await _importDialog.ShowAsync();
            _importDialog = null;
            ++_importRevision;
            var source = _pendingImport;
            _pendingImport = null;
            if (result == ContentDialogResult.Primary && source is not null && !_lifetime.IsClosing)
                ImportSubscription(source, SubscriptionInputKind.Import);
            RenderError();
            AnnouncePendingUpload();
            AnnounceSubscriptionNotice();
        }
        catch (Exception error)
        {
            _importDialog = null;
            _pendingImport = null;
            if (_lifetime.IsClosing) return;
            SetError(error.ToString(), error.Message);
            Render();
        }
    }

    private void Retry_Click(object sender, RoutedEventArgs e)
    {
        _dismissedErrors.Clear();
        SourceChanged(SubscriptionInputKind.Retry);
    }

    private TimeSpan LoadNow => Stopwatch.GetElapsedTime(_loadClockOrigin);

    private async Task LoadNextAsync(CancellationToken cancellationToken)
    {
        if (_lifetime.IsClosing || cancellationToken.IsCancellationRequested) return;
        if (_snapshot is null) return;
        var request = _subscriptionLoad.BeginReady(LoadNow);
        if (request is null) return;
        await ExecuteLoadAsync(request, cancellationToken);
    }

    private async Task ExecuteLoadAsync(SubscriptionLoadState.Request request, CancellationToken cancellationToken)
    {
        if (_lifetime.IsClosing) return;
        var source = request.Source;
        string? configureSession = null;
        Exception? loadFailure = null;
        _diagnostics.RecordInfo(
            "subscription.load-started",
            "Started a subscription load",
            new
            {
                request_revision = request.Revision,
                latest_revision = _subscriptionLoad.Revision,
                is_current = _subscriptionLoad.IsCurrent(request),
                session_id = _snapshot?.SessionId,
                sequence = _snapshot?.Sequence
            });
        Render();
        try
        {
            var snapshotBeforeConfigure = _snapshot;
            _diagnostics.RecordInfo(
                "subscription.configure-preflight-snapshot-start",
                "Started the preflight Snapshot before Configure",
                new
                {
                    request_revision = request.Revision,
                    latest_revision = _subscriptionLoad.Revision,
                    session_id = snapshotBeforeConfigure?.SessionId
                });
            var current = await ReadSnapshotAsync(cancellationToken);
            if (_lifetime.IsClosing) return;
            _diagnostics.RecordInfo(
                "subscription.configure-preflight-snapshot-end",
                "Completed the preflight Snapshot before Configure",
                new
                {
                    request_revision = request.Revision,
                    latest_revision = _subscriptionLoad.Revision,
                    session_id = current.SessionId,
                    sequence = current.Sequence
                });
            _diagnostics.RecordInfo(
                "subscription.configure-submit",
                "Submitting a subscription URL to the Go backend",
                new
                {
                    request_revision = request.Revision,
                    latest_revision = _subscriptionLoad.Revision,
                    session_id = current.SessionId,
                    expected_sequence = current.Sequence
                });
            configureSession = current.SessionId;
            var configured = await _control.CallAsync<JsonElement>("Configure", new { session_id = current.SessionId, expected_sequence = current.Sequence, source }, cancellationToken);
            if (_lifetime.IsClosing) return;
            if (_subscriptionLoad.MarkAccepted(request))
            {
                _acceptedSequence = configured.GetProperty("sequence").GetInt64();
                MarkSourceAccepted(source);
                if (request.FeedbackRevision == _subscriptionLoad.FeedbackRevision)
                {
                    _loadError = "";
                    _loadErrorInline = false;
                }
                _diagnostics.RecordInfo(
                    "subscription.load-accepted",
                    "Accepted a subscription load",
                    new
                    {
                        request_revision = request.Revision,
                        latest_revision = _subscriptionLoad.Revision,
                        is_current = _subscriptionLoad.IsCurrent(request),
                        sequence = _acceptedSequence
                    });
            }
            else
            {
                _diagnostics.RecordInfo(
                    "subscription.load-superseded",
                    "A completed subscription load was superseded",
                    new
                    {
                        request_revision = request.Revision,
                        latest_revision = _subscriptionLoad.Revision,
                        is_current = _subscriptionLoad.IsCurrent(request),
                        sequence = current.Sequence
                    });
            }
        }
        catch (Exception error) when (!_lifetime.IsClosing)
        {
            loadFailure = error;
            // Adopt any replacement session before deciding who owns this failure.
            // A Configure submitted to that very session remains current even if the
            // polling snapshot invalidated the old session's feedback while it ran.
            if (!cancellationToken.IsCancellationRequested)
            {
                if (configureSession is not null && configureSession != _snapshot?.SessionId &&
                    _snapshotApplied is { } pendingSnapshot)
                    await pendingSnapshot.Task.WaitAsync(cancellationToken);
                if (configureSession is not null && configureSession != _snapshot?.SessionId)
                    await RefreshSnapshotAsync(cancellationToken);
            }
            _diagnostics.RecordInfo(
                "subscription.load-failed",
                "A subscription load failed",
                new
                {
                    error = error.ToString(),
                    is_current = _subscriptionLoad.IsCurrent(request),
                    request_revision = request.Revision,
                    latest_revision = _subscriptionLoad.Revision
                });
        }
        finally
        {
            SubscriptionLoadState.Request? next = null;
            try
            {
                if (!_lifetime.IsClosing) await RefreshSnapshotAsync(cancellationToken);
                if (loadFailure is not null && !_lifetime.IsClosing)
                    while (_subscriptionLoad.FeedbackDelay(request, LoadNow) is var delay && delay > TimeSpan.Zero)
                        await Task.Delay(delay, cancellationToken);
            }
            finally
            {
                if (loadFailure is not null && !_lifetime.IsClosing && !cancellationToken.IsCancellationRequested &&
                    _subscriptionLoad.OwnsEditorFeedback(request))
                {
                    _subscriptionLoad.AdoptRequestFeedback(request, configureSession, _snapshot?.SessionId);
                    if ((configureSession is null || configureSession == _snapshot?.SessionId) &&
                        _subscriptionLoad.MarkRejected(request, request.FeedbackRevision))
                    {
                        var accepted = _snapshot?.SourceUrl ?? "";
                        bool sameSource = _snapshot?.Configured == true && accepted.Length > 0 && request.Source == accepted;
                        if (sameSource) _subscriptionLoad.MarkAccepted(request);
                        var owner = _snapshot?.Configured == true && !sameSource && accepted.Length > 0
                            ? " Showing profiles from the previously accepted subscription." : "";
                        _loadError = $"Could not load the subscription link: {DiagnosticRedaction.Redact(loadFailure.Message)}.{owner}";
                        _loadErrorInline = request.FeedbackKind == SubscriptionInputKind.Typed;
                        RecordError(loadFailure.ToString());
                    }
                    else if (_subscriptionLoad.SourceDirty && _loadError.Length == 0)
                    {
                        _loadError = "Could not confirm the subscription link in the current service session. Retry to load it again.";
                        _loadErrorInline = request.FeedbackKind == SubscriptionInputKind.Typed;
                    }
                }
                next = _subscriptionLoad.Finish(request, LoadNow);
                if (loadFailure is not null && !_lifetime.IsClosing && !cancellationToken.IsCancellationRequested &&
                    _snapshot is not null && _loadError.Length > 0 && _subscriptionLoad.OwnsEditorFeedback(request))
                    _subscriptionLoad.RearmSettledRejection();
                _diagnostics.RecordInfo(
                    "subscription.load-finished",
                    "Finished a subscription load",
                    new
                    {
                        request_revision = request.Revision,
                        latest_revision = _subscriptionLoad.Revision,
                        next_revision = next?.Revision,
                        source_dirty = _subscriptionLoad.SourceDirty,
                        is_loading = _subscriptionLoad.IsLoading
                    });
                if (!_lifetime.IsClosing) Render();
            }
            if (!_lifetime.IsClosing && next is not null) await ExecuteLoadAsync(next, cancellationToken);
        }
        if (!_lifetime.IsClosing) await LoadNextAsync(cancellationToken);
    }

    private void SetSourceText(string value)
    {
        if (_sourceText == value) return;
        _sourceText = value;
        RenderSourceEditor();
    }

    private void RenderSourceEditor()
    {
        if (_lifetime.IsClosing) return;
        var value = _windowActive && SourceEditor.FocusState != FocusState.Unfocused
            ? _sourceText : SubscriptionSourcePresentation.Mask(_sourceText);
        SetSourceEditorText(value);
    }

    private void SetSourceEditorText(string value)
    {
        if (SourceEditor.Text == value) return;
        _updatingSource = true;
        _programmaticSourceText = value;
        try
        {
            SourceEditor.Text = value;
        }
        finally { _updatingSource = false; }
    }

    private void MarkSourceAccepted(string source)
    {
        SetSourceText(source);
        _acceptedInThisWindow = source;
        _renderedSource = source;
    }

    private static string NormalizeSource(string value) =>
        value.Replace("\r\n", "\n").Replace("\r", "\n");

    private void RecordError(string message) => _diagnostics.Record(message, "ui.failure");

    private void SetError(string details, string message, string category = "ui.failure")
    {
        if (_lifetime.IsClosing) return;
        _diagnostics.Record(details, category);
        _errors.Operation = message;
    }

    private void LogsScroll_Loaded(object sender, RoutedEventArgs e) => AttachLogs();

    private void AttachLogs()
    {
        if (_lifetime.IsClosing) return;
        _logs.Attach();
        StartWindowWork(RefreshLogsAsync);
    }

    private void LogsScroll_Unloaded(object sender, RoutedEventArgs e) => _logs.Detach();

    private void ClearLogs_Click(object sender, RoutedEventArgs e) => StartWindowWork(ClearLogsAsync);

    private async Task ClearLogsAsync(CancellationToken cancellationToken)
    {
        try
        {
            if (!await _logs.ClearAsync(cancellationToken) || _lifetime.IsClosing) return;
            if (_clearLogsError.Length > 0)
            {
                _clearLogsError = "";
                RenderError();
            }
            RecordAppStarted();
            await RefreshLogsAsync(cancellationToken);
        }
        catch (Exception error) when (!_lifetime.IsClosing) { RecordError(error.ToString()); _clearLogsError = error.Message; Render(); }
    }

    private async Task RefreshLogsAsync(CancellationToken cancellationToken)
    {
        try
        {
            var error = await _logs.RefreshAsync(cancellationToken);
            if (error is null || error == _logsError || _lifetime.IsClosing) return;
            _logsError = error;
            RenderError();
        }
        catch (Exception error) when (!_lifetime.IsClosing) { RecordError(error.ToString()); _logsError = error.Message; RenderError(); }
    }

    private string ExportHeader =>
        $"DobbyVPN {_version}\nSource commit: {_commit}\nPlatform: {Environment.OSVersion}\nCaptured: {DateTimeOffset.UtcNow:O}\n\n";

    private sealed class LogUploadPreparation
    {
        public string Reference { get; init; } = "";
        public string Destination { get; init; } = "";
        public string Authorization { get; init; } = "";
        public string Provider { get; init; } = "";
        [JsonPropertyName("timeout_seconds")] public long TimeoutSeconds { get; init; }
    }

    private static string LatestUploadPath => NativeDiagnostics.Current.UiPath + ".upload";
    private static string LogUploadDirectory => Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData), "DobbyVPN", "LogUploads");
    // Removes upload directories a closed window left behind. The number of an
    // upload is shown once, right after it; nothing is restored at startup.
    private void CleanupLogUploads()
    {
        try
        {
            Directory.CreateDirectory(LogUploadDirectory);
            using var cleanupGate = new Mutex(false, @"Local\DobbyVPN.LogUploadCleanup");
            bool acquired;
            try { acquired = cleanupGate.WaitOne(TimeSpan.FromSeconds(5)); }
            catch (AbandonedMutexException) { acquired = true; }
            try
            {
                if (acquired) foreach (var directory in Directory.EnumerateDirectories(LogUploadDirectory, "upload-*"))
                {
                    FileStream lease;
                    try { lease = new FileStream(Path.Combine(directory, ".lease"), FileMode.OpenOrCreate, FileAccess.ReadWrite, FileShare.None); }
                    catch (IOException error) when ((error.HResult & 0xffff) is 32 or 33) { continue; }
                    catch (Exception error) { _diagnostics.Record(error.ToString(), "logs.upload.cleanup.lease"); continue; }
                    try
                    {
                        using (lease)
                            foreach (var file in Directory.EnumerateFiles(directory))
                                if (Path.GetFileName(file) != ".lease") File.Delete(file);
                        Directory.Delete(directory, true);
                    }
                    catch (Exception error) { _diagnostics.Record(error.ToString(), "logs.upload.cleanup.directory"); }
                }
            }
            finally { if (acquired) cleanupGate.ReleaseMutex(); }
        }
        catch (Exception error) { _diagnostics.Record(error.ToString(), "logs.upload.restore"); }
    }

    private string? UploadDigestFor(Snapshot snapshot, AutoConnectFailureNotice.UploadOwner? owner)
    {
        if (owner is { } card)
            return AutoFailureShown && _autoFailure.OpenUploadOwner == card ? _autoFailure.UploadDigest(snapshot) : null;
        return !AutoFailureShown && snapshot.CanUploadDisplayedInventory ? snapshot.BackendDigest : null;
    }

    private void UploadLogs_Click(object sender, RoutedEventArgs e)
    {
        if (_snapshot is not { } snapshot) return;
        AutoConnectFailureNotice.UploadOwner? owner = null;
        if (sender == AutoFailureSendButton)
        {
            owner = _autoFailure.OpenUploadOwner;
            if (owner is null) return;
        }
        else if (sender != UploadLogsButton) return;

        var digest = UploadDigestFor(snapshot, owner);
        if (string.IsNullOrEmpty(digest)) return;

        var sessionId = snapshot.SessionId;
        StartWindowWork(token => UploadLogsAsync(sessionId, digest, owner, token));
    }

    private bool CanAnnounceUpload => _windowActive && !_lifetime.IsClosing &&
        (!ErrorShown || AutoFailureShown) && _pendingImport is null;

    private static void AnnounceUpload(FrameworkElement element, string text) =>
        FrameworkElementAutomationPeer.CreatePeerForElement(element)?.RaiseNotificationEvent(
            AutomationNotificationKind.ActionCompleted, AutomationNotificationProcessing.MostRecent,
            text, AutomationProperties.GetAutomationId(element));

    private bool TryCopyUploadText(string text)
    {
        try
        {
            var package = new DataPackage();
            package.SetText(text);
            return Clipboard.SetContentWithOptions(package, new ClipboardContentOptions());
        }
        catch (Exception error)
        {
            RecordError(error.ToString());
            return false;
        }
    }

    private async Task UploadLogsAsync(string sessionId, string digest,
        AutoConnectFailureNotice.UploadOwner? owner, CancellationToken cancellationToken)
    {
        if (_logUploadPresentation.Uploading || _logUploadCancellation is not null || _snapshot is not { } snapshot ||
            snapshot.SessionId != sessionId || UploadDigestFor(snapshot, owner) != digest) return;
        using var upload = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
        _logUploadCancellation = upload;
        SetUploading(true);
        string? failure = null;
        string? temporary = null;
        string? privateDirectory = null;
        FileStream? lease = null;
        string? confirmed = null;
        try
        {
            await _control.CallAsync<JsonElement>("FlushDiagnostics", new { }, upload.Token);
            var directory = LogUploadDirectory;
            Directory.CreateDirectory(directory);
            using (var createGate = new Mutex(false, @"Local\DobbyVPN.LogUploadCleanup"))
            {
                createGate.WaitOne();
                try
                {
                    privateDirectory = Path.Combine(directory, "upload-" + Guid.NewGuid().ToString("N"));
                    Directory.CreateDirectory(privateDirectory);
                    lease = new FileStream(Path.Combine(privateDirectory, ".lease"), FileMode.CreateNew, FileAccess.ReadWrite, FileShare.None);
                }
                finally { createGate.ReleaseMutex(); }
            }
            temporary = Path.Combine(privateDirectory, "archive.gz");
            await using (var output = new FileStream(temporary, FileMode.CreateNew, FileAccess.Write, FileShare.None, 65536, true))
                await _diagnostics.ExportAsync(output, ExportHeader, upload.Token, requireComplete: true);
            upload.Token.ThrowIfCancellationRequested();
            // Preparation follows archive creation so it fences the exact bytes.
            var archiveBytes = new FileInfo(temporary).Length;
            LogUploadPreparation prepared;
            try
            {
                prepared = await _control.CallAsync<LogUploadPreparation>("PrepareLogUpload",
                    new { session_id = sessionId, digest, archive_bytes = archiveBytes }, upload.Token);
            }
            catch (BackendCommandException refusal)
            {
                // Only PrepareLogUpload supplies a user-facing refusal. Never display transport details.
                failure = LogUploadPresentation.RefusalMessage(refusal.Code, refusal.UserMessage);
                return;
            }
            upload.Token.ThrowIfCancellationRequested();
            await LogUpload.PutAsync(temporary, prepared.Destination, prepared.Authorization, prepared.TimeoutSeconds, upload.Token);
            confirmed = prepared.Reference;
            var receipt = await LogUpload.SaveReceiptAsync(LatestUploadPath, confirmed, prepared.Provider,
                DateTimeOffset.UtcNow, error =>
                {
                    if (!_lifetime.IsClosing) RecordError(error.ToString());
                },
                error => _diagnostics.Record(error.ToString(), "logs.upload.latest.cleanup"));
            confirmed = receipt.Reference;
            failure = receipt.Warning;
        }
        catch (OperationCanceledException) when (upload.IsCancellationRequested) { }
        catch (Exception error) when (!_lifetime.IsClosing)
        {
            RecordError(error.ToString());
            if (confirmed is null) failure = "Log upload didn't finish. Try again, or use Share to export them.";
        }
        finally
        {
            try
            {
                lease?.Dispose();
                if (privateDirectory is not null) Directory.Delete(privateDirectory, true);
            }
            catch (Exception error)
            {
                _diagnostics.Record(error.ToString(), "logs.upload.cleanup");
                const string cleanup = "Could not remove the temporary log archive.";
                failure = failure is null ? cleanup : failure + "\n" + cleanup;
            }
            _logUploadCancellation = null;
            if (!_lifetime.IsClosing)
            {
                SetUploading(false);
                CompleteUploadFeedback(owner, confirmed, failure);
            }
        }
    }

    private void SendLogs_Click(object sender, RoutedEventArgs e)
    {
        if (sender == AutoFailureShareButton && AutoFailureShown && _autoFailure.OpenUploadOwner is { } owner)
            StartWindowWork(token => SendLogsAsync(owner, token));
        else if (sender == SendLogsButton && !AutoFailureShown)
            StartWindowWork(token => SendLogsAsync(null, token));
    }

    private async Task SendLogsAsync(AutoConnectFailureNotice.UploadOwner? owner, CancellationToken cancellationToken)
    {
        if (_lifetime.IsClosing || cancellationToken.IsCancellationRequested) return;
        if (_exportingLogs) return;
        _exportingLogs = true;
        ClearAutoFailureShareError();
        RenderLogShare();
        global::Windows.Foundation.IAsyncInfo? pickerOperation = null;
        try
        {
            var picker = new FileSavePicker(AppWindow.Id) { SuggestedFileName = "DobbyVPN-logs" };
            picker.FileTypeChoices.Add("Compressed diagnostics", new List<string> { ".gz" });
            var operation = picker.PickSaveFileAsync();
            pickerOperation = operation;
            _savePickerOperation = operation;
            RecordSavePickerOperationState("opened", operation);
            _diagnostics.RecordInfo("window.file-picker-open", "Opened the system file picker for log export", new
            {
                process_id = Environment.ProcessId,
            });
            var file = await operation.AsTask(cancellationToken);
            RecordSavePickerOperationState("await-returned", operation);
            _diagnostics.RecordInfo("window.file-picker-returned", "The system file picker returned to the log export", new
            {
                process_id = Environment.ProcessId,
                selected = file is not null,
                destination = file?.Path,
            });
            if (_lifetime.IsClosing || cancellationToken.IsCancellationRequested) return;
            if (file is not null)
            {
                using var flush = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
                flush.CancelAfter(TimeSpan.FromSeconds(1));
                try
                {
                    await _control.CallAsync<JsonElement>("FlushDiagnostics", new { }, flush.Token);
                }
                catch (Exception) when (!cancellationToken.IsCancellationRequested)
                {
                    // The control client records failures. Export the retained files even if the backend is gone.
                }
                if (_lifetime.IsClosing || cancellationToken.IsCancellationRequested) return;
                await _diagnostics.SaveAsync(file.Path, ExportHeader);
                _diagnostics.RecordInfo("logs.export.saved", "Saved the log export", new
                {
                    destination = file.Path,
                });
            }
        }
        catch (Exception error) when (!_lifetime.IsClosing)
        {
            RecordError(error.ToString());
            const string message = "Logs could not be saved. Try another location.";
            if (owner is { } card)
            {
                if (!RetainsShareError(card)) return;
                _shareErrorOwner = card;
                _autoFailureShareError = message;
                _shareAnnouncementPending = true;
            }
            else
                SetExportError(message);
            RenderError();
        }
        finally
        {
            if (pickerOperation is not null)
                RecordSavePickerOperationState("await-finally", pickerOperation);
            _savePickerOperation = null;
            _exportingLogs = false;
            if (!_lifetime.IsClosing) RenderLogShare();
        }
    }
}
