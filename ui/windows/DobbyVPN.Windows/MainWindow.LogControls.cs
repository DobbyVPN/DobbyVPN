using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Automation;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Media;

namespace DobbyVPN.Windows;

public sealed partial class MainWindow
{
    private string VersionLine
    {
        get
        {
            var commit = _commit.Trim();
            var version = $"doBBYVPN {_version}";
            return commit is "" or "N/A" ? version : $"{version} · {commit[..Math.Min(8, commit.Length)]}";
        }
    }

    private LogUploadPresentation _logUploadPresentation;
    private AutoConnectFailureNotice.UploadOwner? _uploadFeedbackOwner;
    private AutoConnectFailureNotice.UploadOwner? _shareErrorOwner;
    private bool _shareAnnouncementPending;

    private void SetUploadAvailable(bool available)
    {
        if (_logUploadPresentation.Available == available) return;
        _logUploadPresentation = _logUploadPresentation with { Available = available };
        RenderLogUpload();
    }

    private void RenderLogShare()
    {
        foreach (var button in new[] { SendLogsButton, AutoFailureShareButton })
        {
            button.IsEnabled = !_exportingLogs;
            button.Foreground = Palette(_exportingLogs ? "Muted" : "Ink");
            button.BorderBrush = Palette(_exportingLogs ? "Rule" : "Ink");
        }
        RenderAutoFailureUploadFeedback();
    }

    private void SetUploading(bool uploading)
    {
        if (uploading)
        {
            ClearAutoFailureShareError();
            _uploadFeedbackOwner = null;
            CloseUploadResult();
            CloseUploadError();
        }
        _logUploadPresentation = _logUploadPresentation with { Uploading = uploading };
        RenderLogUpload();
    }

    private void RenderLogUpload()
    {
        Grid.SetColumnSpan(SendLogsButton, _logUploadPresentation.SendColumnSpan);
        RenderProviderAction(UploadLogsButton, UploadLogsLabel, UploadIcon, UploadSpinner, _logUploadPresentation);
        RenderAutoFailureLogUpload();
        RenderUploadFeedback();
    }

    private void RenderAutoFailureLogUpload()
    {
        var state = _logUploadPresentation with
        {
            Available = _logUploadPresentation.Available && _autoFailure.UploadDigest(_snapshot) is not null,
        };
        Grid.SetColumnSpan(AutoFailureShareButton, state.SendColumnSpan);
        RenderProviderAction(AutoFailureSendButton, AutoFailureSendLabel, AutoFailureUploadIcon, AutoFailureUploadSpinner, state);
    }

    private void RenderProviderAction(Button button, TextBlock label, Microsoft.UI.Xaml.Shapes.Path icon,
        ProgressRing spinner, LogUploadPresentation state)
    {
        button.Visibility = state.Visible ? Visibility.Visible : Visibility.Collapsed;
        button.IsEnabled = state.CanStart;
        button.Background = Palette(state.CanStart ? "Ink" : "Rule");
        button.Foreground = Palette(state.CanStart ? "Surface" : "Muted");
        label.Text = state.Title;
        icon.Stroke = button.Foreground;
        icon.Visibility = state.Uploading ? Visibility.Collapsed : Visibility.Visible;
        spinner.Foreground = button.Foreground;
        spinner.IsActive = state.Uploading;
        AutomationProperties.SetName(button, state.AccessibleName);
    }

    private bool CanPresentUploadFeedback =>
        _uploadFeedbackOwner is not { } owner || _autoFailure.OwnsUploadFeedback(owner, _snapshot);

    private bool CanPresentUploadResult => CanPresentUploadFeedback ||
        _uploadFeedbackOwner is { } owner && _snapshot is not null && _autoFailure.RetainsConnectedFeedback(owner, _snapshot);

    private void RenderUploadFeedback()
    {
        UploadStatusPanel.Visibility = CanPresentUploadResult && UploadStatusText.Text.Length > 0
            ? Visibility.Visible : Visibility.Collapsed;
        UploadErrorPanel.Visibility = CanPresentUploadFeedback && UploadErrorText.Text.Length > 0
            ? Visibility.Visible : Visibility.Collapsed;
        RenderAutoFailureUploadFeedback();
    }

    private bool ShareErrorBelongsToOpenCard() =>
        AutoFailureShown && _shareErrorOwner is { } owner &&
        _autoFailure.OpenUploadOwner == owner && _autoFailure.OwnsUploadFeedback(owner, _snapshot);

    private void ClearAutoFailureShareError()
    {
        _shareErrorOwner = null;
        _shareAnnouncementPending = false;
        _autoFailureShareError = "";
    }

    private void RenderAutoFailureUploadFeedback()
    {
        var feedback = ShareErrorBelongsToOpenCard() ? _autoFailureShareError : "";
        if (feedback.Length == 0 && UploadFeedbackBelongsToOpenCard())
            feedback = UploadErrorText.Text.Length > 0 ? UploadErrorText.Text :
                UploadStatusText.Text.Length > 0 ? "Logs uploaded " + UploadStatusText.Text : "";
        if (AutoFailureFeedback.Text != feedback) AutoFailureFeedback.Text = feedback;
        AutoFailureFeedback.Visibility = feedback.Length > 0 ? Visibility.Visible : Visibility.Collapsed;
    }

    private void CompleteUploadFeedback(AutoConnectFailureNotice.UploadOwner? owner, string? reference, string? error)
    {
        var retainsCardFeedback = owner is not { } card || _autoFailure.RetainsLogFeedback(card, _snapshot);
        if (!retainsCardFeedback && (reference is null || owner is not { } connected ||
            !_autoFailure.RetainsConnectedFeedback(connected, _snapshot))) return;
        _uploadFeedbackOwner = owner;
        if (reference is not null) ShowUploadResult(reference);
        if (error is not null && retainsCardFeedback) ShowUploadError(error);
    }

    private bool UploadFeedbackBelongsToOpenCard() =>
        AutoFailureShown && _uploadFeedbackOwner is { } owner &&
        _autoFailure.OpenUploadOwner == owner && _autoFailure.OwnsUploadFeedback(owner, _snapshot);

    private void DiscardStaleAutoUploadFeedback()
    {
        if (_uploadFeedbackOwner is not { } owner || _autoFailure.RetainsLogFeedback(owner, _snapshot)) return;
        if (UploadErrorText.Text.Length > 0) CloseUploadError();
        if (UploadStatusText.Text.Length > 0 && _autoFailure.RetainsConnectedFeedback(owner, _snapshot)) return;
        _uploadFeedbackOwner = null;
        CloseUploadResult();
    }

    private void ShowUploadResult(string reference)
    {
        if (UploadStatusText.Text == reference) return;
        ResetCopy(UploadCopy);
        UploadStatusText.Text = reference;
        var spoken = "Logs uploaded " + reference;
        AutomationProperties.SetName(UploadStatusText, spoken);
        _resultAnnouncementPending = true;
        RenderUploadFeedback();
        AnnouncePendingUpload();
    }

    private void ShowUploadError(string message)
    {
        if (message.Length == 0 || UploadErrorText.Text == message) return;
        ResetCopy(UploadErrorCopy);
        UploadErrorText.Text = message;
        _errorAnnouncementPending = true;
        RenderUploadFeedback();
        UploadErrorViewport.ChangeView(null, 0, null, disableAnimation: true);
        AnnouncePendingUpload();
    }

    private bool _resultAnnouncementPending;
    private bool _errorAnnouncementPending;

    private void AnnouncePendingUpload()
    {
        if (!CanAnnounceUpload) return;
        DiscardStaleAutoUploadFeedback();
        if (_shareAnnouncementPending && ShareErrorBelongsToOpenCard())
        {
            _shareAnnouncementPending = false;
            AnnounceUpload(AutoFailureFeedback, _autoFailureShareError);
        }
        var forCard = UploadFeedbackBelongsToOpenCard();
        // Footer feedback waits until the modal surface closes.
        if (AutoFailureShown && !forCard) return;
        if (_resultAnnouncementPending && CanPresentUploadResult)
        {
            _resultAnnouncementPending = false;
            AnnounceUpload(forCard ? AutoFailureFeedback : UploadStatusText, AutomationProperties.GetName(UploadStatusText));
        }
        if (_errorAnnouncementPending && CanPresentUploadFeedback)
        {
            _errorAnnouncementPending = false;
            AnnounceUpload(forCard ? AutoFailureFeedback : UploadErrorText, UploadErrorText.Text);
        }
    }

    private void CloseUploadResult()
    {
        ResetCopy(UploadCopy);
        _resultAnnouncementPending = false;
        UploadStatusPanel.Visibility = Visibility.Collapsed;
        UploadStatusText.Text = "";
        AutomationProperties.SetName(UploadStatusText, "");
        RenderAutoFailureUploadFeedback();
    }

    private void CloseUploadError()
    {
        ResetCopy(UploadErrorCopy);
        _errorAnnouncementPending = false;
        UploadErrorPanel.Visibility = Visibility.Collapsed;
        UploadErrorText.Text = "";
        RenderAutoFailureUploadFeedback();
    }

    private void DismissUpload_Click(object sender, RoutedEventArgs e) => CloseUploadResult();
    private void DismissUploadError_Click(object sender, RoutedEventArgs e) => CloseUploadError();

    private void CopyUpload_Click(object sender, RoutedEventArgs e) =>
        CopyNotice(UploadCopy, UploadStatusText.Text, "Upload ID copied");

    private void CopyUploadError_Click(object sender, RoutedEventArgs e) =>
        CopyNotice(UploadErrorCopy, UploadErrorText.Text, "Upload error copied");

    // A replacement or failed write invalidates only this button's pending confirmation.
    private readonly Dictionary<Button, DispatcherTimer> _copyTimers = new();

    private void CopyNotice(Button button, string original, string announcement)
    {
        ResetCopy(button);
        if (original.Length == 0 || !TryCopyUploadText(original)) return;
        var timer = new DispatcherTimer { Interval = TimeSpan.FromSeconds(2) };
        timer.Tick += (_, _) =>
        {
            if (_copyTimers.GetValueOrDefault(button) == timer) ResetCopy(button);
        };
        _copyTimers[button] = timer;
        timer.Start();
        SetCopied(button, true);
        AnnounceUpload(button, announcement);
    }

    private void ResetCopy(Button button)
    {
        if (!_copyTimers.Remove(button, out var timer)) return;
        timer.Stop();
        SetCopied(button, false);
    }

    private void SetCopied(Button button, bool copied)
    {
        var icon = button == UploadCopy ? UploadCopyIcon : UploadErrorCopyIcon;
        var check = button == UploadCopy ? UploadCheck : UploadErrorCheck;
        icon.Visibility = copied ? Visibility.Collapsed : Visibility.Visible;
        check.Visibility = copied ? Visibility.Visible : Visibility.Collapsed;
        AutomationProperties.SetItemStatus(button, copied ? "Copied" : "");
    }

    private const double LogMinHeight = 120;

    // Give up tray rows before shrinking the detail viewports. Reserve the actual footer
    // and success heights even when the window is at its supported minimum.
    private void SizeTray()
    {
        var height = Root.ActualHeight;
        if (height <= 0) return;
        var budget = height - LogButtonsRow.ActualHeight - VersionRow.ActualHeight;
        var wrapped = PublicIPPanel.Visibility == Visibility.Visible
            ? Math.Max(PublicIPPanel.ActualHeight - PublicIPArrow.ActualHeight, 0)
            : 0;
        var logFloor = Math.Max(LogMinHeight - wrapped, 0);
        var fixedControls = ConnectionControlsPanel.ActualHeight;
        if (ActiveFailurePanel.Visibility == Visibility.Visible)
            fixedControls += 32 - ActiveFailurePanel.ActualHeight;
        var space = budget - SeparatorRow.ActualHeight - fixedControls;
        if (UploadStatusPanel.Visibility == Visibility.Visible) space -= UploadStatusPanel.ActualHeight;
        if (UploadErrorPanel.Visibility == Visibility.Visible)
        {
            // Scale both the text and its line box once. Keep only integral lines in view.
            var scale = _uiSettings.TextScaleFactor;
            var line = Math.Ceiling(18 * scale);
            if (Math.Abs(UploadErrorText.FontSize - 12 * scale) > 0.01) UploadErrorText.FontSize = 12 * scale;
            if (UploadErrorText.LineHeight != line) UploadErrorText.LineHeight = line;
            var trim = UploadErrorPanel.Padding.Top + UploadErrorPanel.Padding.Bottom + UploadErrorPanel.BorderThickness.Bottom;
            var lines = Math.Clamp(Math.Floor((space - logFloor - trim) / line), 1, 6);
            if (UploadErrorViewport.MaxHeight != lines * line) UploadErrorViewport.MaxHeight = lines * line;
            space -= UploadErrorPanel.ActualHeight;
        }
        logFloor = Math.Clamp(space, 0, logFloor);
        if (Math.Abs(LogRow.MinHeight - logFloor) > 0.5) LogRow.MinHeight = logFloor;

        var rowHeight = ProfileList.Children.OfType<FrameworkElement>().Select(row => row.ActualHeight).DefaultIfEmpty(0).Max();
        var fourRows = 4 * Math.Max(rowHeight, 42) + 5 * 6;
        var tray = Math.Max(Math.Min(budget - 135 - budget / 4, fourRows), 54);
        var margins = ConnectionsTray.Margin.Top + ConnectionsTray.Margin.Bottom;
        var room = budget - ControlsRow.ActualHeight - SeparatorRow.ActualHeight - UploadRow.ActualHeight - logFloor;
        var wanted = Math.Max(Math.Min(tray + margins, room), 0);
        if (Math.Abs(TrayRow.Height.Value - wanted) > 0.5) TrayRow.Height = new GridLength(wanted);
    }

    private double FailurePanelAvailableHeight =>
        Math.Max(0, Root.ActualHeight - LogButtonsRow.ActualHeight - VersionRow.ActualHeight -
            SeparatorRow.ActualHeight - UploadRow.ActualHeight - LogRow.MinHeight);

    private void ConstrainActiveFailureDetails()
    {
        if (Root.ActualHeight <= 0 || ActiveFailurePanel.Visibility != Visibility.Visible) return;
        var fixedControls = Math.Max(0, ConnectionControlsPanel.ActualHeight - ActiveFailurePanel.ActualHeight);
        var wanted = Math.Min(160, Math.Max(0, FailurePanelAvailableHeight - fixedControls));
        if (Math.Abs(ActiveFailureViewport.MaxHeight - wanted) > 0.5)
            ActiveFailureViewport.MaxHeight = wanted;
    }
}
