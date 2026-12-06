import { useMutation } from "@tanstack/react-query";
import { rejectCall } from "@/services/calls";
import { clearIncoming } from "@/stores/calls";

export const useRejectCall = () =>
  useMutation({
    mutationFn: async (vars: { sid: string; callId: string }) => {
      try {
        await rejectCall(vars.sid, vars.callId);
      } catch {}
    },
    onSettled: (_data, _err, vars) => clearIncoming(vars.sid, vars.callId),
  });
