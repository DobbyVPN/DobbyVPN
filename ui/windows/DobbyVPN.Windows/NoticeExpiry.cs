namespace DobbyVPN.Windows;

internal enum NoticeDismissal
{
    Success,
    PassiveWarning,
    Manual,
}

internal sealed class NoticeExpiry
{
    private Action? _cancel;
    private object? _current;

    internal void Start(NoticeDismissal dismissal, Func<TimeSpan, Action, Action> schedule, Action expire)
    {
        Clear();
        var delay = dismissal switch
        {
            NoticeDismissal.Success => TimeSpan.FromSeconds(5),
            NoticeDismissal.PassiveWarning => TimeSpan.FromSeconds(10),
            _ => TimeSpan.Zero,
        };
        if (delay == TimeSpan.Zero) return;

        var identity = new object();
        _current = identity;
        _cancel = schedule(delay, () =>
        {
            if (!ReferenceEquals(_current, identity)) return;
            _current = null;
            _cancel = null;
            expire();
        });
    }

    internal void Clear()
    {
        _current = null;
        _cancel?.Invoke();
        _cancel = null;
    }
}
