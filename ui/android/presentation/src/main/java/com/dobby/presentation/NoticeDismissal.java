package com.dobby.presentation;

/** A zero timeout leaves the card visible until dismissed by its existing owner. */
public enum NoticeDismissal {
    SUCCESS(5_000), PASSIVE_WARNING(10_000), MANUAL(0);

    private final long timeoutMillis;

    NoticeDismissal(long timeoutMillis) { this.timeoutMillis = timeoutMillis; }

    public long timeoutMillis() { return timeoutMillis; }
}
