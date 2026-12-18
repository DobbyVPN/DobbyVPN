package com.dobby.presentation;

import java.net.URI;
import java.util.List;
import java.util.Locale;
import java.util.Set;
import java.util.function.BiFunction;
import java.util.function.BooleanSupplier;

/** One explicit request. Only the core owns the accepted URL and commits the inventory. */
public final class SubscriptionRefresh {
    private SubscriptionRefresh() {}

    public record Owner(String session, long sequence, long generation, long network,
                        String source, String digest, boolean configured, boolean disconnected) {
        public boolean ready() {
            return disconnected && !session.isEmpty() && (!configured || !digest.isEmpty());
        }

        private boolean sameSession(Owner other) {
            return other.ready() && session.equals(other.session) && generation == other.generation
                    && network == other.network;
        }

        public boolean stillAcceptedBy(Owner latest) {
            return configured && !digest.isEmpty() && sameSession(latest) && latest.configured
                    && latest.sequence >= sequence && source.equals(latest.source) && digest.equals(latest.digest);
        }

        // A periodic snapshot may already have reached the UI while the command was in flight.
        public boolean canPublish(Owner latest, Owner observed) {
            return sameSession(latest) && (equals(latest) || latest.equals(observed));
        }
    }

    public static boolean disconnected(String state, String primaryAction, boolean active,
                                       boolean recovering, boolean cleanupComplete,
                                       boolean pendingTarget, boolean restoring) {
        return !active && !recovering && cleanupComplete && !pendingTarget && !restoring
                && ("START".equals(primaryAction) || ("IDLE".equals(state) && "NONE".equals(primaryAction)))
                && ("IDLE".equals(state) || "CONFIGURED".equals(state) || "FAILED".equals(state));
    }

    public static boolean validSource(String source) {
        try {
            URI uri = URI.create(source);
            return "https".equalsIgnoreCase(uri.getScheme()) && uri.getHost() != null && !uri.getHost().isEmpty();
        } catch (IllegalArgumentException invalid) {
            return false;
        }
    }

    public record Reply(String digest, long sequence, String code, String message) {
        public static Reply accepted(String digest, long sequence) {
            if (digest.isEmpty() || sequence < 0) throw new IllegalArgumentException("Invalid refresh response");
            return new Reply(digest, sequence, "", "");
        }

        public static Reply rejected(String code, String message) {
            return new Reply("", -1, code, message);
        }
    }

    public interface Backend {
        Owner snapshot() throws Exception;
        Reply refresh(String session, long sequence, String digest) throws Exception;
        Reply configure(String session, long sequence, String source) throws Exception;
    }

    public record Notice(String text, boolean success) {}

    public record Outcome(Notice notice, Reply receipt, boolean awaitingSnapshot, boolean confirmedReplacementRejection) {
        public Outcome(Notice notice, Reply receipt, boolean awaitingSnapshot) {
            this(notice, receipt, awaitingSnapshot, false);
        }
    }

    /** Retains one manual load and its outcome across UI observer replacement. */
    public static final class Retained<T> {
        public static final class Attempt {
            public final Owner owner;
            public final String source;
            private volatile boolean current = true;
            private boolean noticeDismissed;

            private Attempt(Owner owner, String source) {
                this.owner = owner;
                this.source = source;
            }

            public boolean current() { return current; }
        }

        public record Completion<T>(Attempt attempt, Outcome outcome, T snapshot) {
            public Owner confirmedRejectedOwner(String editor, Owner latest, Owner observed, Owner displayed) {
                var saved = attempt.owner;
                return attempt.current() && attempt.source.equals(editor)
                        && outcome != null && outcome.confirmedReplacementRejection()
                        && saved.equals(observed) && saved.stillAcceptedBy(latest) && saved.stillAcceptedBy(displayed) ? saved : null;
            }

            public Notice noticeFor(String editor, Owner owner, Owner observed, boolean freshSnapshot) {
                if (!attempt.current() || attempt.noticeDismissed || !attempt.source.equals(editor) || outcome == null) return null;
                if (freshSnapshot && outcome.awaitingSnapshot() && attempt.owner.sameSession(owner) &&
                        owner.configured && attempt.source.equals(owner.source)) {
                    var receipt = outcome.receipt();
                    // The matching inventory can restore the warning when both
                    // replies went missing, but cannot attribute the write.
                    if (receipt == null && owner.sequence > attempt.owner.sequence) return outcome.notice();
                    if (receipt != null && owner.sequence >= receipt.sequence && receipt.digest.equals(owner.digest)) {
                        return success(attempt.owner, receipt);
                    }
                }
                return attempt.owner.canPublish(owner, observed) ? outcome.notice() : null;
            }
        }

        private Attempt attempt;
        private Completion<T> completion;
        private Runnable observer;
        private volatile Attempt awaitingReadBack;
        private Attempt timedSuccess;
        private Runnable cancelSuccessExpiry;
        private boolean successExpired;

        // The owner updates and observes these fields on the UI thread.
        public Attempt begin(Owner owner, String source) {
            if (awaitingReadBack != null) return null;
            invalidate();
            attempt = new Attempt(owner, source);
            completion = null;
            return attempt;
        }

        public void finish(Attempt completed, Outcome outcome, T snapshot) {
            if (attempt != completed) return;
            completion = new Completion<>(completed, outcome, snapshot);
            awaitingReadBack = completed.current() && outcome != null && outcome.awaitingSnapshot() ? completed : null;
            if (observer != null) observer.run();
        }

        public void invalidate() {
            if (attempt != null) attempt.current = false;
            awaitingReadBack = null;
            dismissNotice();
        }

        public void dismissNotice() {
            if (attempt != null) attempt.noticeDismissed = true;
            if (cancelSuccessExpiry != null) cancelSuccessExpiry.run();
            cancelSuccessExpiry = null;
            timedSuccess = null;
            successExpired = false;
        }

        public Attempt awaitingReadBack() { return awaitingReadBack; }

        /** Only a read started after this completion may release its admission fence. */
        public void readBack(Attempt readFor, Owner owner) {
            if (readFor == null || awaitingReadBack != readFor) return;
            var receipt = completion.outcome().receipt();
            long expectedSequence = receipt == null ? readFor.owner.sequence : receipt.sequence;
            if (!readFor.owner.sameSession(owner) || owner.sequence >= expectedSequence) {
                awaitingReadBack = null;
            }
        }

        /** First display starts the timeout. A new Activity sees the same deadline. */
        public boolean presentSuccess(Attempt displayed, BiFunction<Long, Runnable, Runnable> schedule) {
            if (attempt != displayed || !displayed.current() || displayed.noticeDismissed) return false;
            if (timedSuccess == displayed) return !successExpired;

            timedSuccess = displayed;
            cancelSuccessExpiry = schedule.apply(NoticeDismissal.SUCCESS.timeoutMillis(), () -> {
                if (timedSuccess != displayed || !displayed.current() || successExpired) return;
                successExpired = true;
                cancelSuccessExpiry = null;
                if (observer != null) observer.run();
            });
            return true;
        }

        public boolean successNoticeExpired(Attempt displayed) {
            return timedSuccess == displayed && successExpired;
        }

        public boolean inFlight() {
            return attempt != null && attempt.current() && completion == null;
        }

        public Completion<T> completion() { return completion; }

        public void attach(Runnable callback) { observer = callback; }

        public void detach(Runnable callback) {
            if (observer == callback) observer = null;
        }
    }

    /** A later snapshot can settle the same dirty editor after Activity recreation. */
    public static boolean confirmsEditorSource(String pending, String editor, Owner owner) {
        return pending != null && pending.equals(editor) && owner.configured() && !owner.digest().isEmpty()
                && pending.equals(owner.source());
    }

    public record PathSignature<A, R, D>(String interfaceName, Set<A> addresses, Set<R> routes,
                                          List<D> dnsServers, boolean privateDns, String privateDnsName) {}

    /** Tracks default-path callbacks. The initial callback does not invalidate a fetch. */
    public static final class PathWatch<N, P> {
        private N current;
        private P path;

        public PathWatch(N current, P path) {
            this.current = current;
            this.path = path;
        }

        public synchronized boolean available(N network) {
            if (java.util.Objects.equals(current, network)) return false;
            current = network;
            path = null;
            return true;
        }

        public synchronized boolean lost(N network) {
            return java.util.Objects.equals(current, network) && available(null);
        }

        public synchronized boolean linkChanged(N network, P next) {
            if (!java.util.Objects.equals(current, network)) return false;
            var changed = path != null && !path.equals(next);
            path = next;
            return changed;
        }
    }

    private static final Notice UNKNOWN = new Notice("Could not confirm the subscription update. Try again.", false);

    /** Null means the request was superseded. Never retry a rejected refresh through Configure. */
    public static Notice run(Owner owner, String source, Backend backend, BooleanSupplier current) {
        var outcome = runAttempt(owner, source, backend, current);
        return outcome == null ? null : outcome.notice();
    }

    public static Outcome runAttempt(Owner owner, String source, Backend backend, BooleanSupplier current) {
        if (!owner.ready() || !validSource(source) || !current.getAsBoolean()) return null;
        try {
            if (!owner.equals(backend.snapshot()) || !current.getAsBoolean()) return null;
        } catch (Exception | LinkageError unavailable) {
            return new Outcome(UNKNOWN, null, false);
        }

        Reply reply;
        try {
            reply = owner.configured && source.equals(owner.source)
                    ? backend.refresh(owner.session, owner.sequence, owner.digest)
                    : backend.configure(owner.session, owner.sequence, source);
        } catch (Exception | LinkageError lost) {
            // The core may already have committed. Read back before reporting anything.
            reply = null;
        }
        if (!current.getAsBoolean()) return null;
        Owner after;
        try {
            after = backend.snapshot();
        } catch (Exception | LinkageError unavailable) {
            var receipt = reply != null && !reply.digest.isEmpty() && reply.sequence >= owner.sequence ? reply : null;
            return new Outcome(UNKNOWN, receipt, reply == null || receipt != null);
        }
        if (!current.getAsBoolean() || !owner.sameSession(after) || after.sequence < owner.sequence) return null;
        if (reply == null) {
            return owner.equals(after) || source.equals(after.source) ? new Outcome(UNKNOWN, null, false) : null;
        }
        if (reply.digest.isEmpty()) {
            if (!owner.equals(after)) return null;
            boolean rejectedReplacement = owner.configured && !source.equals(owner.source) && !reply.code.isEmpty();
            return new Outcome(new Notice(failure(reply, owner.configured), false), null, false, rejectedReplacement);
        }
        if (!after.configured || !source.equals(after.source) || !reply.digest.equals(after.digest)
                || reply.sequence != after.sequence) return null;
        return new Outcome(success(owner, reply), null, false);
    }

    private static Notice success(Owner owner, Reply reply) {
        return new Notice(owner.digest.equals(reply.digest) ? "Subscription is up to date" : "Subscription updated", true);
    }

    // Only fixed text goes on screen. Native diagnostics can contain the complete URL.
    private static String failure(Reply reply, boolean saved) {
        String timeout = "The server took too long to respond. Try again.";
        String detail = reply.message.toLowerCase(Locale.ROOT);
        if (reply.code.equals("TIMEOUT") || (reply.code.equals("CANCELED") && reply.message.equals(timeout))
                || detail.contains("timeout") || detail.contains("timed out")
                || detail.contains("deadline exceeded")) return timeout;
        String reason;
        if (reply.code.equals("NO_NETWORK") || detail.contains("network is unreachable")
                || detail.contains("no internet") || detail.contains("no route to host")) {
            reason = "No internet connection.";
        } else if (detail.contains("size limit") || detail.contains("too large")) {
            reason = "The subscription is too large.";
        } else if (detail.contains("certificate") || detail.contains("tls handshake")) {
            reason = "Could not verify the secure connection.";
        } else if (detail.contains("http status") || detail.contains("status code")) {
            reason = "The subscription server returned an error.";
        } else if (reply.code.equals("MALFORMED_CONFIG")) {
            reason = "Invalid subscription.";
        } else if (detail.contains("could not be saved") || detail.contains("failed to save")) {
            reason = "Could not save the subscription.";
        } else if (reply.code.equals("CONFLICT")) {
            reason = "The subscription changed. Try again.";
        } else {
            reason = "Could not load the subscription.";
        }
        return saved ? reason + " Saved profiles are still available." : reason;
    }
}
