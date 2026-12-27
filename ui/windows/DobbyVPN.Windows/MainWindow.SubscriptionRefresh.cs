using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Media.Animation;

namespace DobbyVPN.Windows;

public sealed partial class MainWindow
{
    private readonly Storyboard _refreshSpin = new();
    private CancellationTokenSource? _manualRefresh;
    private long _refreshVersion;
    private bool _noticePending;
    private readonly NoticeExpiry _subscriptionExpiry = new();

    private bool CanRefreshSubscription =>
        !_lifetime.IsClosing && !Busy && !ErrorShown && _pendingImport is null &&
        _snapshot is { } current && SubscriptionRefresh.Disconnected(current) &&
        ValidSubscription(_sourceText.Trim()) &&
        (!current.Configured || _subscriptionLoad.SourceDirty ||
            (current.SourceKind == "URL" && current.SourceUrl == _sourceText.Trim() && current.Digest.Length > 0));

    private void InitializeSubscriptionRefresh()
    {
        var rotation = new DoubleAnimation
        {
            From = 0, To = 360, Duration = new Duration(TimeSpan.FromMilliseconds(850)),
            RepeatBehavior = RepeatBehavior.Forever
        };
        Storyboard.SetTarget(rotation, RefreshRotation);
        Storyboard.SetTargetProperty(rotation, "Angle");
        _refreshSpin.Children.Add(rotation);
        RefreshSubscriptionButton.Click += (_, _) => StartWindowWork(RefreshSubscriptionAsync);
        DismissSubscriptionButton.Click += (_, _) =>
        {
            _subscriptionLoad.DismissManualConfirmationNotice();
            HideSubscriptionNotice();
            RefreshSubscriptionButton.Focus(FocusState.Programmatic);
        };
    }

    private async Task RefreshSubscriptionAsync(CancellationToken lifetime)
    {
        if (!CanRefreshSubscription || _snapshot is not { } before) return;
        var source = _sourceText.Trim();
        if (!HasCurrentRefreshSource(source)) return;
        var restoreAcceptedAccess = _subscriptionLoad.ReplacementRejected;
        var request = _subscriptionLoad.BeginManual(source, LoadNow, SubscriptionNotice.Visibility == Visibility.Visible);
        if (request is null) return;
        using var attempt = CancellationTokenSource.CreateLinkedTokenSource(lifetime);
        _manualRefresh = attempt;
        try
        {
            _debounce?.Cancel();
            _loadError = "";
            HideSubscriptionNotice();
            Render();
            if (_uiSettings.AnimationsEnabled) _refreshSpin.Begin();
            Task<JsonElement> Submit(string method, object parameters, CancellationToken token)
            {
                // TextChanged can be delivered after the native editor already changed.
                if (_lifetime.IsClosing || !_subscriptionLoad.IsCurrent(request) ||
                    !HasCurrentRefreshSource(source) || !SubscriptionRefresh.SameOwner(before, _snapshot))
                    attempt.Cancel();
                token.ThrowIfCancellationRequested();
                return _control.CallAsync<JsonElement>(method, parameters, token, closePipeOnCancellation: method == "Configure");
            }

            var result = await SubscriptionRefresh.RunAsync(before, source, ReadSnapshotAsync, Submit, attempt.Token);
            if (_lifetime.IsClosing || attempt.IsCancellationRequested || result is null ||
                !_subscriptionLoad.IsCurrent(request) || !HasCurrentRefreshSource(source) ||
                !SubscriptionRefresh.SameOwner(before, _snapshot)) return;

            if (result.Observed is { } current)
            {
                if (!current.TryReconcileManualSnapshot(_snapshot!)) return;
                // Do not allow a poll already on the pipe to overwrite the reconciled snapshot.
                _refreshVersion++;
                _snapshot = current;
                SetUploadAvailable(current.CanUploadDisplayedInventory);
                if (current.Configured && current.SourceUrl == source && _subscriptionLoad.MarkAccepted(request))
                {
                    _acceptedSequence = current.Sequence;
                    MarkSourceAccepted(source);
                }
            }

            if (restoreAcceptedAccess && result.ConfirmedReplacementRejection)
                _subscriptionLoad.MarkRejected(request, request.FeedbackRevision);
            if (result.Confirmation is { } receipt) _subscriptionLoad.RememberManualConfirmation(request, receipt);
            ShowSubscriptionNotice(result.Message, result.Success);
        }
        catch (OperationCanceledException) when (attempt.IsCancellationRequested) { }
        finally
        {
            _manualRefresh = null;
            var next = _subscriptionLoad.FinishManual(request, before.Configured && before.SourceUrl == source, LoadNow);
            if (!_lifetime.IsClosing)
            {
                _refreshSpin.Stop();
                Render();
                if (next is not null) await ExecuteLoadAsync(next, lifetime);
            }
        }
    }

    private bool HasCurrentRefreshSource(string source) =>
        _sourceText.Trim() == source &&
        (SourceEditor.Text == _programmaticSourceText || SourceEditor.Text.Trim() == source);

    private void ShowSubscriptionNotice(string message, bool success)
    {
        var color = success ? "SubscriptionSuccess" : "SubscriptionFailure";
        SubscriptionNotice.Background = Palette(color + "Background");
        SubscriptionMessage.Foreground = DismissSubscriptionButton.Foreground = Palette(color);
        SubscriptionMessage.Text = message;
        SubscriptionNotice.Visibility = Visibility.Visible;
        _noticePending = true;
        _subscriptionExpiry.Start(success ? NoticeDismissal.Success : NoticeDismissal.Manual,
            ScheduleSubscriptionExpiry, () =>
            {
                if (_lifetime.IsClosing) return;
                var restoreFocus = DismissSubscriptionButton.FocusState != FocusState.Unfocused;
                HideSubscriptionNotice();
                if (restoreFocus) RefreshSubscriptionButton.Focus(FocusState.Programmatic);
            });
    }

    private Action ScheduleSubscriptionExpiry(TimeSpan delay, Action expire)
    {
        var timer = DispatcherQueue.CreateTimer();
        timer.Interval = delay;
        timer.IsRepeating = false;
        timer.Tick += (_, _) => expire();
        timer.Start();
        return timer.Stop;
    }

    private void HideSubscriptionNotice()
    {
        _subscriptionExpiry.Clear();
        _noticePending = false;
        SubscriptionNotice.Visibility = Visibility.Collapsed;
        SubscriptionMessage.Text = "";
    }

    private void AnnounceSubscriptionNotice()
    {
        if (!_noticePending || !CanAnnounceUpload) return;
        _noticePending = false;
        AnnounceUpload(SubscriptionMessage, SubscriptionMessage.Text);
    }
}
