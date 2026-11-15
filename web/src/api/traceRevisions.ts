import { useQuery } from "@tanstack/react-query";
import { api, poll, result } from "./client";

export function useTraceRevisions(attempt: string, ended: boolean, pinned?: string) {
  const query = useQuery({
    queryKey: ["traces", attempt, ended, pinned || ""],
    queryFn: ({ signal }) => result(
      api.GET("/api/v2/attempts/{id}/trace-revisions", {
        params: { path: { id: attempt }, query: { include: pinned } },
        signal,
      }),
    ),
    refetchInterval: (q) => ended ? false : poll(q.state.fetchFailureCount),
  });
  const selected = query.data?.find((r) => pinned ? r.id === pinned : r.current);
  return { query, selected };
}
