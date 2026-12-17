using System.Globalization;
using Microsoft.UI.Dispatching;
using Microsoft.UI.Text;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Automation;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Controls.Primitives;
using Microsoft.UI.Xaml.Documents;
using Microsoft.UI.Xaml.Input;
using Microsoft.UI.Xaml.Media;

namespace DobbyVPN.Windows;

internal sealed class LogViewport(ScrollViewer scroll, StackPanel rows, MenuFlyout menu,
    ResourceDictionary resources, NativeDiagnostics diagnostics)
{
    private bool _attached;
    private readonly List<(RoutedEvent Event, Delegate Handler)> _inputHandlers = [];
    private long _logRevision;
    private bool _clearingLogs;
    private bool _updatingLogs;
    private long _logRenderGeneration;
    private long _logTailQueueSequence;
    private double _lastLogScrollOffset;
    private double _pendingLogScrollOffset;
    private bool _pendingLogDownScroll;
    private bool _logDirectManipulation;
    private uint? _logScrollbarPointerId;
    private bool _pendingLogUpwardIntent;
    private long? _pendingTailQueue;
    private readonly LogPresentationState _logPresentation = new();
    private readonly Dictionary<LogRowKey, Grid> _rowCache = [];
    private LogRowKey[] _renderedKeys = [];
    private readonly record struct LogRowKey(string Id, string Raw);

    private bool LogScrollGestureActive => _logDirectManipulation || _logScrollbarPointerId.HasValue;

    internal void Attach()
    {
        if (_attached) return;
        _attached = true;
        CaptureLogScrollPosition();
        Listen(UIElement.DoubleTappedEvent, new DoubleTappedEventHandler((_, args) =>
        {
            if (FindLogVerticalScrollBar(args.OriginalSource) is not null) return;
            args.Handled = true;
            menu.ShowAt(scroll, new FlyoutShowOptions { Position = args.GetPosition(scroll) });
        }));
        scroll.SizeChanged += OnScrollSizeChanged;
        rows.SizeChanged += OnRowsSizeChanged;
        Listen(UIElement.PointerWheelChangedEvent, new PointerEventHandler((_, args) =>
        {
            var properties = args.GetCurrentPoint(scroll).Properties;
            if (properties.IsHorizontalMouseWheel || properties.MouseWheelDelta == 0) return;
            if (properties.MouseWheelDelta > 0) RequestLogFollowFreezeForUpwardIntent();
            else RegisterLogDownScrollIntent();
        }));
        Listen(UIElement.KeyDownEvent, new KeyEventHandler((_, args) =>
        {
            switch (args.Key)
            {
                case global::Windows.System.VirtualKey.Up:
                case global::Windows.System.VirtualKey.PageUp:
                case global::Windows.System.VirtualKey.Home:
                    RequestLogFollowFreezeForUpwardIntent();
                    break;
                case global::Windows.System.VirtualKey.Down:
                case global::Windows.System.VirtualKey.PageDown:
                case global::Windows.System.VirtualKey.End:
                    RegisterLogDownScrollIntent();
                    break;
            }
        }));
        Listen(UIElement.PointerPressedEvent, new PointerEventHandler((_, args) =>
        {
            if (_logScrollbarPointerId.HasValue || FindLogVerticalScrollBar(args.OriginalSource) is null) return;
            BeginLogScrollGesture();
            _logScrollbarPointerId = args.Pointer.PointerId;
        }));
        Listen(UIElement.PointerReleasedEvent, new PointerEventHandler((_, args) => EndScrollbarInput(args)));
        Listen(UIElement.PointerCaptureLostEvent, new PointerEventHandler((_, args) => EndScrollbarInput(args)));
        scroll.DirectManipulationStarted += OnScrollDirectManipulationStarted;
        scroll.DirectManipulationCompleted += OnScrollDirectManipulationCompleted;
        scroll.ViewChanged += OnScrollViewChanged;
        RenderLogs();
        if (!_updatingLogs && _logPresentation.FollowsTail) QueueLogTailChangeView(_logRenderGeneration);
    }

    private void Listen(RoutedEvent routedEvent, Delegate handler)
    {
        scroll.AddHandler(routedEvent, handler, true);
        _inputHandlers.Add((routedEvent, handler));
    }

    internal void Detach()
    {
        if (!_attached) return;
        _attached = false;
        ++_logRevision;
        InvalidatePendingRender();
        _logDirectManipulation = false;
        _logScrollbarPointerId = null;
        _logPresentation.CancelScrollGesture();
        foreach (var (routedEvent, handler) in _inputHandlers)
            scroll.RemoveHandler(routedEvent, handler);
        _inputHandlers.Clear();
        scroll.SizeChanged -= OnScrollSizeChanged;
        rows.SizeChanged -= OnRowsSizeChanged;
        scroll.DirectManipulationStarted -= OnScrollDirectManipulationStarted;
        scroll.DirectManipulationCompleted -= OnScrollDirectManipulationCompleted;
        scroll.ViewChanged -= OnScrollViewChanged;
    }

    private void InvalidatePendingRender()
    {
        ++_logRenderGeneration;
        _updatingLogs = false;
        _pendingTailQueue = null;
        _pendingLogUpwardIntent = false;
        _pendingLogDownScroll = false;
    }

    private void BeginLogScrollGesture()
    {
        _pendingLogDownScroll = false;
        if (!LogScrollGestureActive)
            _logPresentation.BeginScrollGesture(scroll.VerticalOffset, scroll.ScrollableHeight);
    }

    private void CompleteLogScrollGesture()
    {
        if (LogScrollGestureActive) return;
        _logPresentation.CompleteScrollGesture();
        if (!_logPresentation.FollowsTail) return;
        RenderLogs();
        QueueLogTailChangeView(_logRenderGeneration);
    }

    private void EndScrollbarInput(PointerRoutedEventArgs args)
    {
        if (_logScrollbarPointerId != args.Pointer.PointerId) return;
        ObserveLogScrollPosition();
        _logScrollbarPointerId = null;
        CompleteLogScrollGesture();
    }

    private void OnScrollSizeChanged(object? sender, SizeChangedEventArgs args)
    {
        RebaseLogScrollGesture();
        if (_logPresentation.FollowsTail) QueueLogTailChangeView(_logRenderGeneration);
        else _pendingLogDownScroll = false;
    }

    private void OnRowsSizeChanged(object? sender, SizeChangedEventArgs args)
    {
        RebaseLogScrollGesture();
        if (_logPresentation.FollowsTail && !_clearingLogs)
            QueueLogTailChangeView(_logRenderGeneration);
    }

    private void OnScrollDirectManipulationStarted(object? sender, object args)
    {
        BeginLogScrollGesture();
        _logDirectManipulation = true;
    }

    private void OnScrollDirectManipulationCompleted(object? sender, object args)
    {
        if (!_logDirectManipulation) return;
        ObserveLogScrollPosition();
        _logDirectManipulation = false;
        CompleteLogScrollGesture();
    }

    private void OnScrollViewChanged(object? sender, ScrollViewerViewChangedEventArgs args)
    {
        ObserveLogScrollPosition(args.IsIntermediate);
        if (!_updatingLogs && !_pendingTailQueue.HasValue && !LogScrollGestureActive &&
            _logPresentation.TryRequestSettledTailAlignment(
                args.IsIntermediate, scroll.VerticalOffset, scroll.ScrollableHeight,
                _logRenderGeneration))
            QueueLogTailChangeView(_logRenderGeneration);
    }

    private void RegisterLogDownScrollIntent()
    {
        if (LogScrollGestureActive) return;
        var remainingRange = scroll.ScrollableHeight - scroll.VerticalOffset;
        if (remainingRange <= 0.5)
        {
            _pendingLogDownScroll = false;
            _pendingLogUpwardIntent = false;
            _logPresentation.FollowTail();
            if (!_clearingLogs) RenderLogs();
            return;
        }
        if (_logPresentation.FollowsTail) return;
        _pendingLogScrollOffset = scroll.VerticalOffset;
        _pendingLogDownScroll = true;
    }

    private void RequestLogFollowFreezeForUpwardIntent()
    {
        _pendingLogDownScroll = false;
        if (scroll.ScrollableHeight > 0.5)
        {
            _logPresentation.Freeze();
            return;
        }

        if (_updatingLogs || _pendingTailQueue.HasValue)
            _pendingLogUpwardIntent = true;
    }

    private static ScrollBar? FindLogVerticalScrollBar(object? source)
    {
        var current = source as DependencyObject;
        while (current is not null)
        {
            if (current is ScrollBar scrollBar)
                return scrollBar.Orientation == Orientation.Vertical ? scrollBar : null;
            current = VisualTreeHelper.GetParent(current);
        }
        return null;
    }

    private void ObserveLogScrollPosition(bool isIntermediate = false)
    {
        var currentOffset = scroll.VerticalOffset;
        if (LogScrollGestureActive)
        {
            _logPresentation.ObserveScrollGesture(currentOffset, scroll.ScrollableHeight, layoutChanged: _updatingLogs);
            CaptureLogScrollPosition();
            return;
        }

        var offsetDelta = currentOffset - _lastLogScrollOffset;
        if (Math.Abs(offsetDelta) <= 0.5)
        {
            if (!isIntermediate && !_updatingLogs && !_pendingTailQueue.HasValue)
                _pendingLogDownScroll = false;
            return;
        }

        // Accumulate small trackpad deltas instead of discarding each fraction of a DIP.
        CaptureLogScrollPosition();
        if (!_pendingLogDownScroll || currentOffset - _pendingLogScrollOffset <= 0.5) return;
        _logPresentation.ObserveDirectedDownScroll(LogPresentationState.AtTail(currentOffset, scroll.ScrollableHeight));
        if (!isIntermediate) _pendingLogDownScroll = false;
        if (!_updatingLogs && _logPresentation.FollowsTail) RenderLogs();
    }

    private void RebaseLogScrollGesture()
    {
        if (LogScrollGestureActive)
            _logPresentation.ObserveScrollGesture(scroll.VerticalOffset, scroll.ScrollableHeight, layoutChanged: true);
    }

    private void CaptureLogScrollPosition()
    {
        _lastLogScrollOffset = scroll.VerticalOffset;
    }

    internal async Task<bool> ClearAsync(CancellationToken cancellationToken)
    {
        if (!_attached || _clearingLogs || cancellationToken.IsCancellationRequested) return false;
        _clearingLogs = true;
        try
        {
            ++_logRevision;
            InvalidatePendingRender();
            await diagnostics.ClearViewAsync();
            _logPresentation.ClearAfterBoundary();
        }
        finally { _clearingLogs = false; }
        if (cancellationToken.IsCancellationRequested) return false;
        // On reload Attach reconciles the old controls with the completed clear.
        RenderLogs();
        return true;
    }

    internal async Task<string?> RefreshAsync(CancellationToken cancellationToken)
    {
        if (!_attached || _clearingLogs || cancellationToken.IsCancellationRequested) return null;
        var revision = ++_logRevision;
        try
        {
            var preview = await diagnostics.EntriesAsync();
            if (revision != _logRevision || cancellationToken.IsCancellationRequested) return null;
            var ingestedBackendEntries = _logPresentation.ReplaceEntries(preview.Entries);
            foreach (var entry in ingestedBackendEntries)
                diagnostics.RecordInfo("logs.backend-ingested", "Backend log entry ingested", new
                {
                    backend_entry_id = entry.EntryId,
                    follows_tail = entry.FollowsTail,
                });
            if (_logPresentation.FollowsTail) RenderLogs();
            return preview.Error;
        }
        catch (Exception error) when (revision != _logRevision || cancellationToken.IsCancellationRequested)
        {
            diagnostics.Record(error.ToString(), "ui.failure");
            return null;
        }
    }

    private static List<NativeDiagnostics.Entry> Shown(IEnumerable<NativeDiagnostics.Entry> entries) =>
        entries.Where(entry => entry.Level is not ("DEBUG" or "TRACE")
            && !entry.Raw.Contains("\"event\":\"logs.backend-ingested\"", StringComparison.Ordinal)).ToList();

    private void RenderLogs()
    {
        if (!_attached || _updatingLogs || _clearingLogs) return;
        var entries = Shown(_logPresentation.VisibleEntries);
        var keys = entries.Select(entry => new LogRowKey(entry.Id, entry.Raw)).ToArray();
        if (keys.SequenceEqual(_renderedKeys)) return;

        var desired = keys.ToHashSet();
        var sameOrder = _renderedKeys.Where(desired.Contains).SequenceEqual(keys.Where(_rowCache.ContainsKey));
        _updatingLogs = true;
        var generation = ++_logRenderGeneration;
        try
        {
            // Leave surviving controls attached on append/trim so selection survives.
            if (!sameOrder) rows.Children.Clear();
            foreach (var key in _renderedKeys)
            {
                if (desired.Contains(key)) continue;
                if (sameOrder) rows.Children.Remove(_rowCache[key]);
                _rowCache.Remove(key);
            }
            for (var i = 0; i < keys.Length; i++)
            {
                if (_rowCache.TryGetValue(keys[i], out var row))
                {
                    if (sameOrder) continue;
                }
                else
                {
                    row = CreateLogRow(entries[i]);
                    _rowCache.Add(keys[i], row);
                }
                rows.Children.Insert(i, row);
            }
            _renderedKeys = keys;
            CaptureLogScrollPosition();
            RebaseLogScrollGesture();
        }
        catch (Exception renderError)
        {
            _updatingLogs = false;
            try { rows.Children.Clear(); }
            catch (Exception cleanupError) { throw new AggregateException(renderError, cleanupError); }
            _rowCache.Clear();
            _renderedKeys = [];
            throw;
        }
        if (!scroll.DispatcherQueue.TryEnqueue(DispatcherQueuePriority.Low, () =>
        {
            if (!_attached || generation != _logRenderGeneration) return;
            _updatingLogs = false;
            CaptureLogScrollPosition();
            RebaseLogScrollGesture();
            if (_logPresentation.FollowsTail)
            {
                RenderLogs();
                if (generation != _logRenderGeneration) return;
            }
            QueueLogTailChangeView(generation);
        }))
            _updatingLogs = false;
    }

    private Grid CreateLogRow(NativeDiagnostics.Entry entry)
    {
        var row = new Grid();
        var highlight = entry.Highlight ?? LogRowPresentation.ForLevel(entry.Level);
        if (highlight != LogHighlight.Neutral)
        {
            var (label, brushKey) = highlight switch
            {
                LogHighlight.Connected => ("Connected", "LogConnected"),
                LogHighlight.Warning => ("Warning", "LogWarning"),
                LogHighlight.Error => ("Error", "LogError"),
                _ => ("", "Muted"),
            };
            row.ColumnDefinitions.Add(new ColumnDefinition { Width = GridLength.Auto });
            row.ColumnDefinitions.Add(new ColumnDefinition { Width = new GridLength(1, GridUnitType.Star) });
            var badge = new TextBlock
            {
                Text = "● " + label, Foreground = (Brush)resources[brushKey], FontFamily = (FontFamily)resources["Mono"],
                FontSize = 11, LineHeight = 16, TextWrapping = TextWrapping.NoWrap, IsTextSelectionEnabled = false,
                IsHitTestVisible = false, VerticalAlignment = VerticalAlignment.Top, Margin = new Thickness(0, 0, 6, 0),
            };
            AutomationProperties.SetName(badge, label);
            AutomationProperties.SetAutomationId(badge, "logs.highlight." + entry.Id);
            row.Children.Add(badge);
        }
        var text = new RichTextBlock
        {
            IsTextSelectionEnabled = true, TextWrapping = TextWrapping.Wrap,
            FontFamily = (FontFamily)resources["Mono"], FontSize = 11, LineHeight = 16,
            Foreground = (Brush)resources["Ink"], ContextFlyout = null, SelectionFlyout = null,
        };
        // The menu belongs to the log area, not to a row: a row replaced while it is open must not close it.
        text.ContextRequested += (_, args) =>
        {
            args.Handled = true;
            menu.ShowAt(scroll, args.TryGetPosition(scroll, out var point)
                ? new FlyoutShowOptions { Position = point } : new FlyoutShowOptions());
        };
        var paragraph = new Paragraph();
        var time = entry.Time?.ToLocalTime().ToString("HH:mm:ss", CultureInfo.InvariantCulture) ?? entry.Timestamp;
        if (time.Length > 0) paragraph.Inlines.Add(new Run { Text = time + "  ", Foreground = (Brush)resources["Muted"] });
        var message = new Run { Text = entry.Message };
        if (entry.Level is "ERROR" or "FATAL" or "PANIC" or "WARN" or "WARNING") message.FontWeight = FontWeights.Bold;
        paragraph.Inlines.Add(message);
        text.Blocks.Add(paragraph);
        if (row.Children.Count > 0)
        {
            Grid.SetColumn(text, 1);
            row.Children.Add(text);
        }
        else
        {
            row.Children.Add(text);
        }
        return row;
    }

    private void QueueLogTailChangeView(long renderGeneration)
    {
        var queueId = ++_logTailQueueSequence;
        if (_updatingLogs) return;
        var queued = scroll.DispatcherQueue.TryEnqueue(DispatcherQueuePriority.Low, () =>
        {
            if (!_attached) return;
            if (_pendingTailQueue == queueId) _pendingTailQueue = null;
            if (renderGeneration != _logRenderGeneration) return;
            if (_clearingLogs || _updatingLogs || LogScrollGestureActive) return;
            if (_pendingLogUpwardIntent)
            {
                _pendingLogUpwardIntent = false;
                _pendingLogDownScroll = false;
                if (scroll.ScrollableHeight > 0.5)
                {
                    _logPresentation.Freeze();
                    return;
                }
                _logPresentation.FollowTail();
            }
            if (!_logPresentation.FollowsTail) return;
            var targetOffset = scroll.ScrollableHeight;
            scroll.ChangeView(null, targetOffset, null, true);
            CaptureLogScrollPosition();
        });
        if (queued) _pendingTailQueue = queueId;
    }
}
