import { create } from "zustand";
import { eventStream, type BrokerEvent } from "@/lib/event-stream";
import { getClientId } from "@/lib/client-id";
import { queryClient, queryKeys } from "@/lib/query";
import type { OpenCall } from "@/lib/webrtc";
import type { CallSummary, IncomingPayload } from "@/types/call";

type State = {
  calls: CallSummary[];
  ownConnections: Map<string, OpenCall>;
  incoming: IncomingPayload | null;
};

export const useCalls = create<State>(() => ({
  calls: [],
  ownConnections: new Map(),
  incoming: null,
}));

// The same call id can show up in two sessions (both ends served by this
// instance), so a call is identified by session id plus call id.
export const callKey = (sessionId: string, callId: string): string => `${sessionId}:${callId}`;

let wired = false;
export const ensureCallsWired = (): void => {
  if (wired) return;
  wired = true;
  eventStream.on((ev: BrokerEvent) => {
    if (ev.type === "call-list") {
      useCalls.setState({ calls: ev.calls });
    } else if (ev.type === "call-status") {
      useCalls.setState((s) => ({
        calls: s.calls.map((c) =>
          c.sessionId === ev.sessionId && c.callId === ev.id
            ? { ...c, status: ev.status, peer: ev.peer, startedAt: ev.startedAt }
            : c,
        ),
      }));
    } else if (ev.type === "call-ended") {
      useCalls.setState((s) => {
        const key = callKey(ev.sessionId, ev.id);
        const conn = s.ownConnections.get(key);
        if (conn) conn.close();
        const next = new Map(s.ownConnections);
        next.delete(key);
        const sameIncoming = s.incoming?.sessionId === ev.sessionId && s.incoming?.callId === ev.id;
        return {
          calls: s.calls.filter((c) => !(c.sessionId === ev.sessionId && c.callId === ev.id)),
          ownConnections: next,
          incoming: sameIncoming ? null : s.incoming,
        };
      });
      void queryClient.invalidateQueries({ queryKey: queryKeys.history });
    } else if (ev.type === "incoming") {
      useCalls.setState({ incoming: { sessionId: ev.sessionId, callId: ev.id, peer: ev.peer, offeredAt: ev.offeredAt } });
    } else if (ev.type === "incoming-claimed") {
      useCalls.setState((s) =>
        s.incoming?.sessionId === ev.sessionId && s.incoming?.callId === ev.id ? { incoming: null } : s,
      );
    }
  });
};

export const isMine = (call: CallSummary): boolean => call.owner === getClientId();

export const registerOwnConnection = (sessionId: string, callId: string, conn: OpenCall): void => {
  useCalls.setState((s) => {
    const next = new Map(s.ownConnections);
    next.set(callKey(sessionId, callId), conn);
    return { ownConnections: next };
  });
};

export const clearIncoming = (sessionId: string, callId: string): void =>
  useCalls.setState((s) =>
    s.incoming?.sessionId === sessionId && s.incoming?.callId === callId ? { incoming: null } : s,
  );
