import {
  ApiResponse,
  LeaderboardEntry,
  Problem,
  ExecutionResult,
  User,
  AdminStats,
  AIUsageStats,
  ActivityLog,
  EmailLog,
  UserProfile,
  UserProblem,
  CommunitySolution,
  ActivityEntry,
  NotificationItem,
  FeedbackItem,
  Broadcast,
  UpdateProblemPayload,
  AIAssistRequest,
  AIAssistResponse,
  PublicUserData,
  UserSearchResult,
  Course,
  CourseWithModules,
  ModuleWithLessons,
  LessonWithSections,
  ProgressResponse,
  LessonProgress,
  Module,
  Lesson,
  LessonSection,
  Project,
  NewLessonSection,
  TestCase,	AllModule,
	SolutionExplanation,
	EmailPreview,
	EmailTemplateId,
	AdminInsightPeriod,
	AdminInsightsResult,
	InsightThread,
	InsightThreadDetail,
	InsightTurnResult,
} from "./types";
import { getCache, setCache, clearCache } from "./cache";

export const API_BASE =
  process.env.NEXT_PUBLIC_API_URL || "http://localhost:8080";

let isRefreshing = false;
let refreshQueue: Array<{ resolve: (v: boolean) => void }> = [];

// Rotation race retry: after a REFRESH_TOKEN_ROTATED response the winning tab
// has already persisted the next token to shared localStorage. Give it a short
// window to do so before retrying once with the updated token.
const ROTATION_RETRY_DELAY_MS = 400;

type RefreshResult = { success: boolean; rotated: boolean };

async function attemptRefresh(token: string): Promise<RefreshResult> {
  try {
    const res = await fetch(`${API_BASE}/auth/refresh`, {
      method: "POST",
      credentials: "include",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ refresh_token: token }),
    });

    let data: any = null;
    try {
      data = await res.json();
    } catch {
      // non-JSON body — treat as failure below
    }

    if (res.status === 401 || res.status === 403) {
      // A freshly-rotated token is a benign concurrent-refresh race, not a
      // dead session — the caller retries with the shared, updated token.
      if (data?.error?.code === "REFRESH_TOKEN_ROTATED") {
        return { success: false, rotated: true };
      }
      return { success: false, rotated: false };
    }
    if (!res.ok) {
      return { success: false, rotated: false };
    }

    if (data?.data?.token) {
      localStorage.setItem("koder_token", data.data.token);
    }
    if (data?.data?.refresh_token) {
      localStorage.setItem("refresh_token", data.data.refresh_token);
    }
    return { success: true, rotated: false };
  } catch {
    return { success: false, rotated: false };
  }
}

async function tryRefreshToken(): Promise<boolean> {
  const refreshToken = localStorage.getItem("refresh_token");
  if (!refreshToken) return false;

  if (isRefreshing) {
    return new Promise((resolve) => refreshQueue.push({ resolve }));
  }
  isRefreshing = true;

  let success = false;
  try {
    let result = await attemptRefresh(refreshToken);

    // Benign rotation race (another tab/context rotated first): wait for the
    // winner to persist the next token, then retry once with it.
    if (!result.success && result.rotated) {
      await new Promise((r) => setTimeout(r, ROTATION_RETRY_DELAY_MS));
      const updatedToken = localStorage.getItem("refresh_token");
      if (updatedToken && updatedToken !== refreshToken) {
        result = await attemptRefresh(updatedToken);
      }
    }

    success = result.success;

    // Hard auth failure (revoked/expired/not-found) — the session is genuinely
    // dead, so drop credentials so a fresh login can start cleanly.
    if (!result.success && !result.rotated) {
      localStorage.removeItem("koder_token");
      localStorage.removeItem("refresh_token");
    }
  } finally {
    isRefreshing = false;
    refreshQueue.forEach((q) => q.resolve(success));
    refreshQueue = [];
  }
  return success;
}

export async function fetchAllModules(): Promise<ApiResponse<AllModule[]>> {
  return fetchApi<AllModule[]>("/admin/all-modules");
}

export async function fetchApi<T>(
  endpoint: string,
  options?: RequestInit,
): Promise<ApiResponse<T>> {
  // Skip auth refresh for auth endpoints to avoid loops
  const isAuthEndpoint = endpoint.startsWith("/auth/");

  // Return cached GET response if fresh
  if (!options?.method || options.method === "GET") {
    const cached = getCache<T>(endpoint);
    if (cached) return { success: true, data: cached };
  }

  const doFetch = async (): Promise<ApiResponse<T>> => {
    const token = !isAuthEndpoint ? localStorage.getItem("koder_token") : null;
    const response = await fetch(`${API_BASE}${endpoint}`, {
      ...options,
      credentials: "include",
      headers: {
        "Content-Type": "application/json",
        ...(token ? { Authorization: `Bearer ${token}` } : {}),
        ...options?.headers,
      },
    });

    let data: ApiResponse<T>;
    try {
      data = await response.json();
    } catch {
      data = {
        success: false,
        data: null,
        error: {
          code: "PARSE_ERROR",
          message: `Server returned ${response.status}`,
        },
      };
    }

    if (!response.ok) {
      const serverError = data?.error as
        | { message?: string; details?: string }
        | undefined;
      if (serverError?.details) {
        (data.error as any).message =
          `${serverError.message}: ${serverError.details}`;
      }
      return { ...data, success: false };
    }

    if (!data.success && data.error) {
      const err = data.error as any;
      const msg = err.details ? `${err.message}: ${err.details}` : err.message;
      throw new Error(msg);
    }

    return data;
  };

  try {
    const result = await doFetch();
    const authErrCode = result.error?.code;
    if (
      !result.success &&
      !isAuthEndpoint &&
      (authErrCode === "AUTH_REQUIRED" ||
        authErrCode === "AUTH_INVALID" ||
        authErrCode === "TOKEN_REVOKED")
    ) {
      const refreshed = await tryRefreshToken();
      if (refreshed) {
        return doFetch();
      }
    }
    // Cache successful GET responses
    if (result.success && (!options?.method || options.method === "GET")) {
      setCache(endpoint, result.data);
    }
    return result;
  } catch (error: any) {
    return {
      success: false,
      data: null,
      error: {
        code: "NETWORK_ERROR",
        message: error.message || "Failed to connect to the server",
      },
    };
  }
}

// ============================================
// API ENDPOINTS
// ============================================

type AuthResponse = {
  token: string;
  refresh_token?: string;
  onboarding?: boolean;
};

function handleAuthResponse(
  res: ApiResponse<AuthResponse>,
): ApiResponse<AuthResponse> {
  if (res.success && res.data) {
    if (res.data.token) {
      localStorage.setItem("koder_token", res.data.token);
    }
    if (res.data.refresh_token) {
      localStorage.setItem("refresh_token", res.data.refresh_token);
    }
  }
  return res;
}

export async function login(data: any): Promise<ApiResponse<AuthResponse>> {
  const res = await fetchApi<AuthResponse>("/auth/login", {
    method: "POST",
    body: JSON.stringify(data),
  });
  return handleAuthResponse(res);
}

export async function register(data: any): Promise<ApiResponse<AuthResponse>> {
  const res = await fetchApi<AuthResponse>("/auth/register", {
    method: "POST",
    body: JSON.stringify(data),
  });
  return handleAuthResponse(res);
}

export async function googleLogin(
  idToken: string,
): Promise<ApiResponse<AuthResponse>> {
  const res = await fetchApi<AuthResponse>("/auth/google", {
    method: "POST",
    body: JSON.stringify({ id_token: idToken }),
  });
  return handleAuthResponse(res);
}

export async function resetPassword(
  token: string,
  password: string,
): Promise<ApiResponse<{ message: string }>> {
  return fetchApi<{ message: string }>("/auth/reset-password", {
    method: "POST",
    body: JSON.stringify({ token, password }),
  });
}

export async function forgotPassword(
  email: string,
): Promise<ApiResponse<{ message: string }>> {
  return fetchApi<{ message: string }>("/auth/forgot-password", {
    method: "POST",
    body: JSON.stringify({ email }),
  });
}

export async function completeOnboarding(
  username: string,
): Promise<ApiResponse<AuthResponse>> {
  const res = await fetchApi<AuthResponse>("/auth/complete-onboarding", {
    method: "POST",
    body: JSON.stringify({ username }),
  });
  return handleAuthResponse(res);
}

export async function linkGoogle(
  idToken: string,
): Promise<ApiResponse<{ token: string }>> {
  return fetchApi<{ token: string }>("/auth/link-google", {
    method: "POST",
    body: JSON.stringify({ id_token: idToken }),
  });
}

export async function logout(): Promise<ApiResponse<{ message: string }>> {
  try {
    return await fetchApi<{ message: string }>("/auth/logout", {
      method: "POST",
    });
  } finally {
    // Always drop credentials locally — even if the server call fails, the
    // client must not keep dead tokens that would trip the next visit to "/".
    localStorage.removeItem("koder_token");
    localStorage.removeItem("refresh_token");
  }
}

export async function checkUsername(
  username: string,
): Promise<ApiResponse<{ username: string; available: boolean }>> {
  return fetchApi<{ username: string; available: boolean }>(
    `/auth/check-username?username=${encodeURIComponent(username)}`,
  );
}

export async function fetchUser(): Promise<ApiResponse<User>> {
  const res = await fetchApi<any>("/me");
  if (res.success && res.data) {
    return {
      success: true,
      data: {
        id: res.data.id,
        name: res.data.name || res.data.student_id || "Student",
        username: res.data.username || res.data.student_id || "",
        studentId: res.data.student_id,
        role: res.data.role || "student",
        colorIndex: res.data.color_index ?? 0,
        xp: res.data.xp || 0,
        level: res.data.level || 1,
        solvedCount: res.data.solved_count || 0,
        attemptedCount: res.data.attempted_count || 0,
        streak: res.data.current_streak_days ?? 0,
        verified: res.data.verified ?? false,
        google_avatar_url: res.data.google_avatar_url,
        google_linked: res.data.google_linked ?? false,
        usernameSet: res.data.username_set ?? true,
        primaryLanguage: res.data.primary_language ?? "go",
      },
    };
  }

  return {
    success: false,
    data: null,
    error: { code: "AUTH_FAILED", message: "Token rejected by server" },
  };
}

export async function updatePrimaryLanguage(
  language: string,
): Promise<ApiResponse<User>> {
  return fetchApi<User>("/me/language", {
    method: "PUT",
    body: JSON.stringify({ language }),
  });
}

export async function updateUsername(
  username: string,
): Promise<ApiResponse<{ message: string }>> {
  return fetchApi<{ message: string }>("/me/username", {
    method: "PUT",
    body: JSON.stringify({ username }),
  });
}

export async function fetchProblems(
  language?: string,
): Promise<ApiResponse<Problem[]>> {
  const params = language ? `?language=${language}` : "";
  return fetchApi<Problem[]>(`/problems${params}`);
}

export async function fetchProblem(
  slug: string,
): Promise<ApiResponse<Problem>> {
  return fetchApi<Problem>(`/problems/${slug}`);
}

export async function submitSolution(
  slug: string,
  code: string,
  language?: string,
): Promise<ApiResponse<ExecutionResult>> {
  return fetchApi<ExecutionResult>(`/submit`, {
    method: "POST",
    body: JSON.stringify({ problem_slug: slug, code: code, language }),
  });
}

export async function testCode(
  slug: string,
  code: string,
  language?: string,
): Promise<ApiResponse<ExecutionResult>> {
  return fetchApi<ExecutionResult>(`/test`, {
    method: "POST",
    body: JSON.stringify({ problem_slug: slug, code: code, language }),
  });
}

export async function formatCode(
  code: string,
  language: "go" | "python",
): Promise<ApiResponse<{ formatted: string }>> {
  return fetchApi<{ formatted: string }>("/api/format", {
    method: "POST",
    body: JSON.stringify({ language, code }),
  });
}

export async function fetchRecentNotifications(): Promise<
  ApiResponse<NotificationItem[]>
> {
  return fetchApi<NotificationItem[]>("/notifications/recent");
}

export async function fetchLeaderboard(
  period: string = "all",
): Promise<ApiResponse<LeaderboardEntry[]>> {
  return fetchApi<LeaderboardEntry[]>(`/leaderboard?period=${period}`);
}

export async function fetchUserById(
  id: string,
): Promise<ApiResponse<PublicUserData>> {
  return fetchApi<PublicUserData>(`/users/${id}`);
}

export async function ingestGitHubRepo(url: string): Promise<ApiResponse<any>> {
  return fetchApi<any>("/admin/ingest", {
    method: "POST",
    body: JSON.stringify({ repo_url: url }),
  });
}

export async function enrichProblem(
  slug: string,
): Promise<ApiResponse<Problem>> {
  return fetchApi<Problem>(`/admin/enrich`, {
    method: "POST",
    body: JSON.stringify({ slug }),
  });
}

export async function aiAssist(
  data: AIAssistRequest,
): Promise<ApiResponse<AIAssistResponse>> {
  return fetchApi<AIAssistResponse>("/admin/ai/assist", {
    method: "POST",
    body: JSON.stringify(data),
  });
}

export async function enrichAllProblems(): Promise<ApiResponse<any>> {
  return fetchApi<any>("/admin/enrich-all", {
    method: "POST",
  });
}

export async function fetchAdminStats(): Promise<ApiResponse<AdminStats>> {
  return fetchApi<AdminStats>("/admin/stats");
}

export async function fetchAdminActivity(): Promise<
  ApiResponse<ActivityLog[]>
> {
  return fetchApi<ActivityLog[]>("/admin/activity");
}

export async function fetchEmailLogs(params?: {
  limit?: number;
  offset?: number;
  status?: string;
  email?: string;
}): Promise<ApiResponse<EmailLog[]>> {
  const qs = new URLSearchParams();
  if (params?.limit) qs.set("limit", String(params.limit));
  if (params?.offset) qs.set("offset", String(params.offset));
  if (params?.status) qs.set("status", params.status);
  if (params?.email) qs.set("email", params.email);
  const query = qs.toString();
  return fetchApi<EmailLog[]>(`/admin/email-logs${query ? `?${query}` : ""}`);
}

export async function fetchAllProblemsAdmin(): Promise<ApiResponse<Problem[]>> {
  return fetchApi<Problem[]>("/admin/problems");
}

export async function fetchUserProfile(): Promise<ApiResponse<UserProfile>> {
  return fetchApi<UserProfile>("/me/profile");
}

export async function updateUserName(name: string): Promise<ApiResponse<User>> {
  return fetchApi<User>("/me/profile", {
    method: "PUT",
    body: JSON.stringify({ name }),
  });
}

export async function updateUserProfile(
  name: string,
  bio: string,
): Promise<ApiResponse<User>> {
  return fetchApi<User>("/me/profile", {
    method: "PUT",
    body: JSON.stringify({ name, bio }),
  });
}

// Community & Likes

export async function fetchCommunitySolutions(
  slug: string,
  limit: number = 3,
): Promise<ApiResponse<CommunitySolution[]>> {
  return fetchApi<CommunitySolution[]>(
    `/problems/${slug}/community-solutions?limit=${limit}`,
  );
}

export async function fetchBestPractices(
  limit: number = 20,
  mine: boolean = false,
): Promise<ApiResponse<CommunitySolution[]>> {
  return fetchApi<CommunitySolution[]>(
    `/best-practices?limit=${limit}${mine ? "&mine=1" : ""}`,
  );
}

export async function likeSubmission(
  submissionId: string,
): Promise<ApiResponse<any>> {
  return fetchApi<any>(`/submissions/${submissionId}/like`, { method: "POST" });
}

export async function unlikeSubmission(
  submissionId: string,
): Promise<ApiResponse<any>> {
  return fetchApi<any>(`/submissions/${submissionId}/like`, {
    method: "DELETE",
  });
}

// AI Solution Explanations (Best Practices)

// Upstream AI failures (details === "upstream_error") are transient provider
// errors. Retry once after a short backoff instead of surfacing a 502 to the
// student; non-upstream failures return immediately.
async function retryUpstream<T>(
  fn: () => Promise<ApiResponse<T>>,
  retries = 1,
  delayMs = 3000,
): Promise<ApiResponse<T>> {
  let res = await fn();
  for (let i = 0; i < retries; i++) {
    if (res.success) return res;
    const err = res.error as { details?: string } | undefined;
    if (err?.details !== "upstream_error") return res;
    await new Promise((r) => setTimeout(r, delayMs));
    res = await fn();
  }
  return res;
}

export async function explainSolution(
  submissionId: string,
): Promise<ApiResponse<{ cached: boolean; explanation: SolutionExplanation }>> {
  return retryUpstream<{ cached: boolean; explanation: SolutionExplanation }>(() =>
    fetchApi<{ cached: boolean; explanation: SolutionExplanation }>("/ai/explain", {
      method: "POST",
      body: JSON.stringify({ submission_id: submissionId }),
    }),
  );
}

export async function explainSolutionChat(
  submissionId: string,
  question: string,
): Promise<ApiResponse<{ answer: string }>> {
  return retryUpstream<{ answer: string }>(() =>
    fetchApi<{ answer: string }>("/ai/explain/chat", {
      method: "POST",
      body: JSON.stringify({ submission_id: submissionId, question }),
    }),
  );
}

// ============================================
// SSE streaming clients
// ============================================
// POST /ai/explain and /ai/explain/chat stream Server-Sent Events while a
// cache miss is generated. Frame shapes (the client discriminates by key):
//   data: {"delta":"..."}                         incremental generated text
//   data: {"cached":false,"explanation":{...}}    final validated analysis
//   data: {"error":{"code","message"}}            mid-stream failure
//   data: [DONE]                                  normal termination
// Cached responses and pre-stream failures arrive as ordinary JSON, so the
// client inspects the content-type instead of assuming SSE.

type ExplainStreamHandlers = {
  onDelta: (delta: string) => void;
  onFinal?: (explanation: SolutionExplanation, cached: boolean) => void;
  onError?: (code: string, message: string) => void;
};

function parseStreamFrame(
  line: string,
): { done?: boolean; delta?: string; cached?: boolean; explanation?: SolutionExplanation; error?: { code: string; message: string } } | null {
  if (!line.startsWith("data:")) return null;
  const payload = line.slice(5).trim();
  if (payload === "[DONE]") return { done: true };
  try {
    return JSON.parse(payload) as any;
  } catch {
    return null;
  }
}

async function consumeExplainStream(
  endpoint: string,
  body: unknown,
  handlers: ExplainStreamHandlers,
): Promise<boolean> {
  const attempt = async (): Promise<{ ok: boolean; retryAuth?: boolean }> => {
    const token = localStorage.getItem("koder_token");
    let response: Response;
    try {
      response = await fetch(`${API_BASE}${endpoint}`, {
        method: "POST",
        credentials: "include",
        headers: {
          "Content-Type": "application/json",
          ...(token ? { Authorization: `Bearer ${token}` } : {}),
        },
        body: JSON.stringify(body),
      });
    } catch {
      return { ok: false };
    }

    if (response.status === 401 || response.status === 403) {
      return { ok: false, retryAuth: true };
    }

    const contentType = response.headers.get("content-type") || "";

    // Cache hit or pre-stream error — plain JSON.
    if (contentType.includes("application/json")) {
      let data: any = null;
      try {
        data = await response.json();
      } catch {
        data = null;
      }
      if (!response.ok || data?.error) {
        const code = data?.error?.code || "EXPLAIN_FAILED";
        const message = data?.error?.message || "The AI could not answer.";
        handlers.onError?.(code, message);
        return { ok: false };
      }
      // Plain JSON carries three shapes: a cache-hit explanation, a buffered
      // cache-miss explanation (servers without Flush support or older
      // backends that never stream), and a buffered chat answer. Route all of
      // them — a missed explanation or chat answer is the whole payload, so it
      // must reach the handlers or the UI silently never responds.
      if (data?.data?.explanation) {
        handlers.onFinal?.(data.data.explanation, Boolean(data.data.cached));
      } else if (typeof data?.data?.answer === "string") {
        handlers.onDelta?.(data.data.answer);
      }
      return { ok: true };
    }

    if (!response.ok || !response.body) {
      handlers.onError?.(
        "EXPLAIN_FAILED",
        "The AI could not answer. Please try again.",
      );
      return { ok: false };
    }

    // text/event-stream — parse frames incrementally as they arrive.
    const reader = response.body.getReader();
    const decoder = new TextDecoder();
    let buffer = "";
    let ok = true;
    let closed = false;
    try {
      while (!closed) {
        const { done, value } = await reader.read();
        if (done) break;
        buffer += decoder.decode(value, { stream: true });
        let idx = buffer.indexOf("\n\n");
        while (idx !== -1) {
          const rawEvent = buffer.slice(0, idx);
          buffer = buffer.slice(idx + 2);
          for (const line of rawEvent.split("\n")) {
            const frame = parseStreamFrame(line);
            if (!frame) continue;
            if (frame.done) {
              closed = true;
              break;
            }
            if (frame.delta) {
              handlers.onDelta(frame.delta);
            } else if (frame.explanation) {
              handlers.onFinal?.(frame.explanation, Boolean(frame.cached));
            } else if (frame.error) {
              ok = false;
              handlers.onError?.(frame.error.code, frame.error.message);
            }
          }
          if (closed) break;
          idx = buffer.indexOf("\n\n");
        }
      }
    } catch {
      ok = false;
    }
    return { ok };
  };

  let result = await attempt();
  if (result.retryAuth) {
    const refreshed = await tryRefreshToken();
    if (refreshed) {
      result = await attempt();
    } else {
      handlers.onError?.("AUTH_REQUIRED", "Session expired. Please log in again.");
    }
  }
  return result.ok;
}

export async function explainSolutionStream(
  submissionId: string,
  handlers: ExplainStreamHandlers,
): Promise<boolean> {
  return consumeExplainStream("/ai/explain", { submission_id: submissionId }, handlers);
}

export async function explainSolutionChatStream(
  submissionId: string,
  question: string,
  handlers: ExplainStreamHandlers,
): Promise<boolean> {
  return consumeExplainStream(
    "/ai/explain/chat",
    { submission_id: submissionId, question },
    handlers,
  );
}

// Community Contributions
export async function submitContribution(data: any): Promise<ApiResponse<any>> {
  return fetchApi<any>("/user-problems", {
    method: "POST",
    body: JSON.stringify(data),
  });
}

export async function fetchUserActivity(
  year?: number,
): Promise<ApiResponse<ActivityEntry[]>> {
  const params = year ? `?year=${year}` : "";
  return fetchApi<ActivityEntry[]>(`/me/activity${params}`);
}

export async function fetchMyContributions(): Promise<
  ApiResponse<UserProblem[]>
> {
  return fetchApi<UserProblem[]>("/me/contributions");
}

export async function fetchPendingContributions(): Promise<ApiResponse<any>> {
  return fetchApi<any>("/admin/user-problems/pending");
}

export async function approveContribution(
  id: string,
  notes: string,
): Promise<ApiResponse<any>> {
  return fetchApi<any>(`/admin/user-problems/${id}/approve`, {
    method: "PATCH",
    body: JSON.stringify({ admin_notes: notes }),
  });
}

export async function rejectContribution(
  id: string,
  notes: string,
): Promise<ApiResponse<any>> {
  return fetchApi<any>(`/admin/user-problems/${id}/reject`, {
    method: "PATCH",
    body: JSON.stringify({ admin_notes: notes }),
  });
}

export async function toggleProblemVisibility(
  id: string,
  visible: boolean,
): Promise<ApiResponse<any>> {
  return fetchApi<any>(`/admin/problems/${id}/visibility`, {
    method: "PATCH",
    body: JSON.stringify({ visible }),
  });
}

export async function publishAllDrafts(): Promise<
  ApiResponse<{ published: number }>
> {
  return fetchApi<{ published: number }>("/admin/problems/publish-all", {
    method: "POST",
  });
}

export async function updateProblem(
  id: string,
  data: UpdateProblemPayload,
): Promise<ApiResponse<Problem>> {
  return fetchApi<Problem>(`/admin/problems/${id}`, {
    method: "PUT",
    body: JSON.stringify(data),
  });
}

export async function fetchProblemTestCases(
  id: string,
): Promise<ApiResponse<TestCase[]>> {
  return fetchApi<TestCase[]>(`/admin/problems/${id}/test-cases`);
}

export async function updateTestCase(
  id: string,
  data: {
    input?: any;
    expected?: string;
    is_hidden?: boolean;
    ordinal?: number;
  },
): Promise<ApiResponse<TestCase>> {
  return fetchApi<TestCase>(`/admin/test-cases/${id}`, {
    method: "PATCH",
    body: JSON.stringify(data),
  });
}

// Feedback

export async function submitFeedback(data: {
  type: string;
  title: string;
  description: string;
  priority: string;
  screenshot_url?: string;
  is_anonymous: boolean;
  problem_slug?: string;
  code_snippet?: string;
  error_message?: string;
}): Promise<ApiResponse<any>> {
  return fetchApi<any>("/feedback", {
    method: "POST",
    body: JSON.stringify(data),
  });
}

export async function fetchMyFeedback(): Promise<ApiResponse<FeedbackItem[]>> {
  return fetchApi<FeedbackItem[]>("/feedback/mine");
}

export async function fetchAdminFeedback(
  status?: string,
): Promise<ApiResponse<FeedbackItem[]>> {
  const params = status ? `?status=${status}` : "";
  return fetchApi<FeedbackItem[]>(`/admin/feedback${params}`);
}

export async function fetchAdminFeedbackCounts(): Promise<
  ApiResponse<Record<string, number>>
> {
  return fetchApi<Record<string, number>>("/admin/feedback/counts");
}

export async function fetchProblemReports(): Promise<
  ApiResponse<FeedbackItem[]>
> {
  return fetchApi<FeedbackItem[]>("/admin/problem-reports");
}

export async function updateFeedbackStatus(
  id: string,
  status: string,
  adminNotes?: string,
): Promise<ApiResponse<any>> {
  return fetchApi<any>(`/admin/feedback/${id}`, {
    method: "PATCH",
    body: JSON.stringify({ status, admin_notes: adminNotes }),
  });
}

export async function deleteAccount(): Promise<
  ApiResponse<{ message: string }>
> {
  return fetchApi<{ message: string }>("/me/delete-account", {
    method: "POST",
  });
}

// Broadcasts

export async function fetchActiveBroadcasts(): Promise<
  ApiResponse<Broadcast[]>
> {
  return fetchApi<Broadcast[]>("/me/broadcasts");
}

export async function dismissBroadcast(id: string): Promise<ApiResponse<any>> {
  return fetchApi<any>(`/me/broadcasts/${id}/dismiss`, { method: "POST" });
}

export async function fetchAllBroadcasts(): Promise<ApiResponse<Broadcast[]>> {
  return fetchApi<Broadcast[]>("/admin/broadcasts");
}

export async function createBroadcast(data: {
  type: string;
  priority: string;
  title: string;
  message: string;
  action_label?: string;
  action_url?: string;
}): Promise<ApiResponse<Broadcast>> {
  return fetchApi<Broadcast>("/admin/broadcasts", {
    method: "POST",
    body: JSON.stringify(data),
  });
}

export async function sendProblemReminder(data: {
  problem_slug: string;
  subject?: string;
  message?: string;
  cta_label?: string;
  cta_url?: string;
  test_email?: string;
  send_to_all?: boolean;
}): Promise<ApiResponse<{ attempted: number; sent: number; failed: number }>> {
  return fetchApi<{ attempted: number; sent: number; failed: number }>(
    "/admin/broadcast-emails",
    {
      method: "POST",
      body: JSON.stringify(data),
    },
  );
}

export async function sendBestPracticesAnnouncement(data: {
  subject?: string;
  cta_url?: string;
  test_email?: string;
  send_to_all?: boolean;
}): Promise<ApiResponse<{ attempted: number; sent: number; failed: number }>> {
  return fetchApi<{ attempted: number; sent: number; failed: number }>(
    "/admin/broadcast-best-practices",
    {
      method: "POST",
      body: JSON.stringify(data),
    },
  );
}

/**
 * Renders a transactional email for inspection. Nothing is sent.
 * Clears the 30s GET cache for this endpoint first so a preview always shows
 * the current template data.
 */
export async function previewEmailTemplate(params: {
  template: EmailTemplateId;
  problem_slug?: string;
  cta_url?: string;
  subject?: string;
}): Promise<ApiResponse<EmailPreview>> {
  const search = new URLSearchParams({ template: params.template });
  if (params.problem_slug) search.set("problem_slug", params.problem_slug);
  if (params.cta_url) search.set("cta_url", params.cta_url);
  if (params.subject) search.set("subject", params.subject);

  clearCache("/admin/email-preview");
  return fetchApi<EmailPreview>(`/admin/email-preview?${search.toString()}`);
}

export async function deactivateBroadcast(
  id: string,
): Promise<ApiResponse<any>> {
  return fetchApi<any>(`/admin/broadcasts/${id}/deactivate`, {
    method: "PATCH",
  });
}

export async function activateBroadcast(id: string): Promise<ApiResponse<any>> {
  return fetchApi<any>(`/admin/broadcasts/${id}/activate`, { method: "PATCH" });
}

export async function deleteBroadcast(id: string): Promise<ApiResponse<any>> {
  return fetchApi<any>(`/admin/broadcasts/${id}`, { method: "DELETE" });
}

export async function changePassword(
  currentPassword: string,
  newPassword: string,
): Promise<ApiResponse<any>> {
  return fetchApi<any>("/auth/change-password", {
    method: "POST",
    body: JSON.stringify({
      current_password: currentPassword,
      new_password: newPassword,
    }),
  });
}

export async function fetchAIUsageStats(): Promise<ApiResponse<AIUsageStats>> {
  return fetchApi<AIUsageStats>("/admin/ai/usage");
}

export async function searchUsers(
  q: string,
): Promise<ApiResponse<UserSearchResult[]>> {
  return fetchApi<UserSearchResult[]>(
    `/admin/users/search?q=${encodeURIComponent(q)}`,
  );
}

export async function toggleUserVerified(
  id: string,
): Promise<ApiResponse<{ verified: boolean }>> {
  return fetchApi<{ verified: boolean }>(`/admin/users/${id}/verified`, {
    method: "PATCH",
  });
}

export async function adminResetPassword(
  id: string,
  password: string,
): Promise<ApiResponse<{ message: string }>> {
  return fetchApi<{ message: string }>(`/admin/users/${id}/reset-password`, {
    method: "POST",
    body: JSON.stringify({ password }),
  });
}

// ── Curriculum CMS API ──

// Student endpoints
export async function fetchCourses(): Promise<ApiResponse<Course[]>> {
  return fetchApi<Course[]>("/learn/courses");
}

export async function fetchCourse(
  slug: string,
): Promise<ApiResponse<CourseWithModules>> {
  return fetchApi<CourseWithModules>(
    `/learn/courses/${encodeURIComponent(slug)}`,
  );
}

export async function fetchModule(
  courseSlug: string,
  moduleSlug: string,
): Promise<ApiResponse<ModuleWithLessons>> {
  return fetchApi<ModuleWithLessons>(
    `/learn/courses/${encodeURIComponent(courseSlug)}/modules/${encodeURIComponent(moduleSlug)}`,
  );
}

export async function fetchLesson(
  courseSlug: string,
  moduleSlug: string,
  lessonSlug: string,
): Promise<ApiResponse<LessonWithSections>> {
  return fetchApi<LessonWithSections>(
    `/learn/courses/${encodeURIComponent(courseSlug)}/modules/${encodeURIComponent(moduleSlug)}/lessons/${encodeURIComponent(lessonSlug)}`,
  );
}

export async function fetchProgress(): Promise<ApiResponse<ProgressResponse>> {
  return fetchApi<ProgressResponse>("/learn/progress");
}

export async function completeLesson(
  lessonId: string,
): Promise<
  ApiResponse<{ lesson_progress: LessonProgress; xp_awarded: number }>
> {
  const res = await fetchApi<{
    lesson_progress: LessonProgress;
    xp_awarded: number;
  }>(`/learn/lessons/${lessonId}/complete`, {
    method: "POST",
  });
  if (res.success) {
    clearCache("/learn");
  }
  return res;
}

// Admin endpoints
export async function fetchAllCourses(): Promise<ApiResponse<Course[]>> {
  return fetchApi<Course[]>("/admin/courses");
}

export async function createCourse(
  data: Partial<Course>,
): Promise<ApiResponse<Course>> {
  return fetchApi<Course>("/admin/courses", {
    method: "POST",
    body: JSON.stringify(data),
  });
}

export async function updateCourse(
  id: string,
  data: Partial<Course>,
): Promise<ApiResponse<Course>> {
  return fetchApi<Course>(`/admin/courses/${id}`, {
    method: "PUT",
    body: JSON.stringify(data),
  });
}

export async function deleteCourse(
  id: string,
): Promise<ApiResponse<{ status: string }>> {
  return fetchApi<{ status: string }>(`/admin/courses/${id}`, {
    method: "DELETE",
  });
}

export async function toggleCourseVisibility(
  id: string,
): Promise<ApiResponse<Course>> {
  return fetchApi<Course>(`/admin/courses/${id}/visibility`, {
    method: "PATCH",
  });
}

export async function fetchModules(
  courseId: string,
): Promise<ApiResponse<Module[]>> {
  return fetchApi<Module[]>(`/admin/courses/${courseId}/modules`);
}

export async function createModule(
  courseId: string,
  data: Partial<Module>,
): Promise<ApiResponse<Module>> {
  return fetchApi<Module>(`/admin/courses/${courseId}/modules`, {
    method: "POST",
    body: JSON.stringify(data),
  });
}

export async function updateModule(
  id: string,
  data: Partial<Module>,
): Promise<ApiResponse<Module>> {
  return fetchApi<Module>(`/admin/modules/${id}`, {
    method: "PUT",
    body: JSON.stringify(data),
  });
}

export async function deleteModule(
  id: string,
): Promise<ApiResponse<{ status: string }>> {
  return fetchApi<{ status: string }>(`/admin/modules/${id}`, {
    method: "DELETE",
  });
}

export async function toggleModuleVisibility(
  id: string,
): Promise<ApiResponse<Module>> {
  return fetchApi<Module>(`/admin/modules/${id}/visibility`, {
    method: "PATCH",
  });
}

export async function toggleModuleLock(
  id: string,
): Promise<ApiResponse<Module>> {
  return fetchApi<Module>(`/admin/modules/${id}/lock`, {
    method: "PATCH",
  });
}

export async function fetchLessons(
  moduleId: string,
): Promise<ApiResponse<Lesson[]>> {
  return fetchApi<Lesson[]>(`/admin/modules/${moduleId}/lessons`);
}

export async function createLesson(
  moduleId: string,
  data: {
    lesson: Partial<Lesson>;
    sections?: Partial<LessonSection>[];
    dependency_ids?: string[];
  },
): Promise<ApiResponse<Lesson>> {
  return fetchApi<Lesson>(`/admin/modules/${moduleId}/lessons`, {
    method: "POST",
    body: JSON.stringify(data),
  });
}

export async function updateLesson(
  id: string,
  data: Partial<Lesson>,
): Promise<ApiResponse<Lesson>> {
  return fetchApi<Lesson>(`/admin/lessons/${id}`, {
    method: "PUT",
    body: JSON.stringify(data),
  });
}

export async function deleteLesson(
  id: string,
): Promise<ApiResponse<{ status: string }>> {
  return fetchApi<{ status: string }>(`/admin/lessons/${id}`, {
    method: "DELETE",
  });
}

export async function toggleLessonVisibility(
  id: string,
): Promise<ApiResponse<Lesson>> {
  return fetchApi<Lesson>(`/admin/lessons/${id}/visibility`, {
    method: "PATCH",
  });
}

export async function fetchProjects(
  lessonId: string,
): Promise<ApiResponse<Project[]>> {
  return fetchApi<Project[]>(`/admin/lessons/${lessonId}/projects`);
}

export async function createProject(
  lessonId: string,
  data: Partial<Project>,
): Promise<ApiResponse<Project>> {
  return fetchApi<Project>(`/admin/lessons/${lessonId}/projects`, {
    method: "POST",
    body: JSON.stringify(data),
  });
}

export async function updateProject(
  id: string,
  data: Partial<Project>,
): Promise<ApiResponse<Project>> {
  return fetchApi<Project>(`/admin/projects/${id}`, {
    method: "PUT",
    body: JSON.stringify(data),
  });
}

export async function deleteProject(
  id: string,
): Promise<ApiResponse<{ status: string }>> {
  return fetchApi<{ status: string }>(`/admin/projects/${id}`, {
    method: "DELETE",
  });
}

export async function toggleProjectVisibility(
  id: string,
): Promise<ApiResponse<Project>> {
  return fetchApi<Project>(`/admin/projects/${id}/visibility`, {
    method: "PATCH",
  });
}

// ── Section CRUD (Admin) ──

export async function fetchLessonSections(
  lessonId: string,
): Promise<ApiResponse<LessonSection[]>> {
  return fetchApi<LessonSection[]>(`/admin/lessons/${lessonId}/sections`);
}

export async function createSection(
  lessonId: string,
  data: NewLessonSection,
): Promise<ApiResponse<LessonSection>> {
  return fetchApi<LessonSection>(`/admin/lessons/${lessonId}/sections`, {
    method: "POST",
    body: JSON.stringify(data),
  });
}

export async function updateSection(
  id: string,
  data: Partial<LessonSection>,
): Promise<ApiResponse<LessonSection>> {
  return fetchApi<LessonSection>(`/admin/sections/${id}`, {
    method: "PUT",
    body: JSON.stringify(data),
  });
}

export async function deleteSection(
  id: string,
): Promise<ApiResponse<{ status: string }>> {
  return fetchApi<{ status: string }>(`/admin/sections/${id}`, {
    method: "DELETE",
  });
}

export async function reorderSections(
  lessonId: string,
  orderedIds: string[],
): Promise<ApiResponse<{ status: string }>> {
  return fetchApi<{ status: string }>(
    `/admin/lessons/${lessonId}/sections/reorder`,
    {
      method: "PUT",
      body: JSON.stringify({ ordered_ids: orderedIds }),
    },
  );
}

export async function updateLessonDependencies(
  lessonId: string,
  dependencyIds: string[],
): Promise<ApiResponse<{ status: string }>> {
  return fetchApi<{ status: string }>(
    `/admin/lessons/${lessonId}/dependencies`,
    {
      method: "PUT",
      body: JSON.stringify({ dependency_ids: dependencyIds }),
    },
  );
}

// ── Problem module locks ──

export interface ModuleLock {
  module_name: string;
  locked?: boolean;
  created_at?: string;
}

export async function fetchModuleLocks(): Promise<ApiResponse<ModuleLock[]>> {
  return fetchApi<ModuleLock[]>("/me/module-locks");
}

export async function toggleProblemModuleLock(
  moduleName: string,
): Promise<ApiResponse<ModuleLock>> {
  return fetchApi<ModuleLock>(
    `/admin/module-locks/${encodeURIComponent(moduleName)}`,
    {
      method: "POST",
    },
  );
}

export async function deleteProblemModule(
  moduleName: string,
): Promise<ApiResponse<{ module_name: string; status: string }>> {
  return fetchApi<{ module_name: string; status: string }>(
    `/admin/problem-modules/${encodeURIComponent(moduleName)}`,
    {
      method: "DELETE",
    },
  );
}

// ── Module metadata (display names, pinning) ──

export interface ModuleMeta {
  module_name: string;
  display_name: string;
  is_pinned: boolean;
  created_at: string;
}

export async function fetchModuleMeta(): Promise<ApiResponse<ModuleMeta[]>> {
  return fetchApi<ModuleMeta[]>("/me/module-meta");
}

export async function upsertModuleMeta(
  moduleName: string,
  displayName: string,
): Promise<ApiResponse<ModuleMeta>> {
  return fetchApi<ModuleMeta>(
    `/admin/module-meta/${encodeURIComponent(moduleName)}`,
    {
      method: "PUT",
      body: JSON.stringify({ display_name: displayName }),
    },
  );
}

export async function setModulePin(
  moduleName: string,
  pinned: boolean,
): Promise<ApiResponse<ModuleMeta>> {
  return fetchApi<ModuleMeta>(
    `/admin/module-meta/${encodeURIComponent(moduleName)}/pin`,
    {
      method: "PATCH",
      body: JSON.stringify({ pinned }),
    },
  );
}

// Admin AI insights — asks the platform a question. Numbers in the response are
// computed server-side by SQL; the narrative is grounded in them. This legacy
// one-shot endpoint is kept for scripts; the UI uses saved threads below.
export async function fetchAdminInsights(params: {
  question?: string;
  period?: AdminInsightPeriod;
}): Promise<ApiResponse<AdminInsightsResult>> {
  return fetchApi<AdminInsightsResult>("/admin/ai/insights", {
    method: "POST",
    body: JSON.stringify({
      question: params.question ?? "",
      period: params.period ?? "today",
    }),
  });
}

// ── Conversational analyst threads ─────────────────────────────────────────

export async function fetchInsightThreads(): Promise<
  ApiResponse<InsightThread[]>
> {
  return fetchApi<InsightThread[]>("/admin/ai/threads");
}

export async function createInsightThread(params?: {
  title?: string;
  period?: AdminInsightPeriod;
}): Promise<ApiResponse<InsightThread>> {
  const res = await fetchApi<InsightThread>("/admin/ai/threads", {
    method: "POST",
    body: JSON.stringify({
      title: params?.title ?? "",
      period: params?.period ?? "today",
    }),
  });
  clearCache("/admin/ai/threads");
  return res;
}

export async function fetchInsightThread(
  id: string,
): Promise<ApiResponse<InsightThreadDetail>> {
  return fetchApi<InsightThreadDetail>(`/admin/ai/threads/${id}`);
}

export async function updateInsightThread(
  id: string,
  params: { title?: string; period?: AdminInsightPeriod },
): Promise<ApiResponse<InsightThread>> {
  const res = await fetchApi<InsightThread>(`/admin/ai/threads/${id}`, {
    method: "PATCH",
    body: JSON.stringify({
      title: params.title ?? "",
      period: params.period ?? "",
    }),
  });
  clearCache("/admin/ai/threads");
  return res;
}

export async function deleteInsightThread(
  id: string,
): Promise<ApiResponse<{ status: string }>> {
  const res = await fetchApi<{ status: string }>(`/admin/ai/threads/${id}`, {
    method: "DELETE",
  });
  clearCache("/admin/ai/threads");
  return res;
}

export type InsightStreamHandlers = {
  onDelta: (delta: string) => void;
  onFinal?: (result: InsightTurnResult) => void;
  onError?: (code: string, message: string) => void;
};

type InsightFrame = {
  delta?: string;
  error?: { code: string; message: string };
  report?: InsightTurnResult["report"];
  snapshot?: InsightTurnResult["snapshot"];
} & Partial<InsightTurnResult>;

// POST /admin/ai/threads/{id}/messages streams the narrative as SSE and ends
// with one frame carrying the validated report + snapshot. Auth expiry is
// retried once after a token refresh, mirroring the explain stream client.
export async function streamInsightMessage(
  threadId: string,
  params: { question: string; period?: AdminInsightPeriod; subjectId?: string },
  handlers: InsightStreamHandlers,
): Promise<boolean> {
  const attempt = async (): Promise<{ ok: boolean; retryAuth?: boolean }> => {
    const token = localStorage.getItem("koder_token");
    let response: Response;
    try {
      response = await fetch(`${API_BASE}/admin/ai/threads/${threadId}/messages`, {
        method: "POST",
        credentials: "include",
        headers: {
          "Content-Type": "application/json",
          ...(token ? { Authorization: `Bearer ${token}` } : {}),
        },
        body: JSON.stringify({
          question: params.question,
          period: params.period ?? "today",
          subject_id: params.subjectId ?? "",
        }),
      });
    } catch {
      handlers.onError?.("NETWORK_ERROR", "Could not reach the server.");
      return { ok: false };
    }

    if (response.status === 401 || response.status === 403) {
      return { ok: false, retryAuth: true };
    }

    const contentType = response.headers.get("content-type") || "";

    // Pre-stream validation errors and non-flush servers answer with plain JSON.
    if (contentType.includes("application/json")) {
      let data: any = null;
      try {
        data = await response.json();
      } catch {
        data = null;
      }
      if (!response.ok || data?.error) {
        handlers.onError?.(
          data?.error?.code || "ADMIN_INSIGHTS_FAILED",
          data?.error?.message || "The analyst could not answer that.",
        );
        return { ok: false };
      }
      const result = data?.data as InsightTurnResult | undefined;
      if (result?.report && result?.snapshot) {
        handlers.onFinal?.(result);
        return { ok: true };
      }
      handlers.onError?.("EMPTY_RESPONSE", "The analyst returned nothing.");
      return { ok: false };
    }

    if (!response.ok || !response.body) {
      handlers.onError?.(
        "ADMIN_INSIGHTS_FAILED",
        "The analyst could not answer that. Please try again.",
      );
      return { ok: false };
    }

    const reader = response.body.getReader();
    const decoder = new TextDecoder();
    let buffer = "";
    let ok = true;
    let closed = false;
    let sawFinal = false;
    // An error frame is reported exactly as it arrived; the generic
    // "connection dropped" text must not overwrite the real cause.
    let errorReported = false;

    try {
      while (!closed) {
        const { done, value } = await reader.read();
        if (done) break;
        buffer += decoder.decode(value, { stream: true });
        let idx = buffer.indexOf("\n\n");
        while (idx !== -1) {
          const rawEvent = buffer.slice(0, idx);
          buffer = buffer.slice(idx + 2);
          for (const line of rawEvent.split("\n")) {
            if (!line.startsWith("data:")) continue;
            const payload = line.slice(5).trim();
            if (payload === "[DONE]") {
              closed = true;
              break;
            }
            let frame: InsightFrame | null = null;
            try {
              frame = JSON.parse(payload) as InsightFrame;
            } catch {
              frame = null;
            }
            if (!frame) continue;
            if (typeof frame.delta === "string" && frame.delta.length > 0) {
              handlers.onDelta(frame.delta);
            } else if (frame.error) {
              ok = false;
              errorReported = true;
              handlers.onError?.(frame.error.code, frame.error.message);
            } else if (frame.report && frame.snapshot) {
              sawFinal = true;
              handlers.onFinal?.(frame as InsightTurnResult);
            }
          }
          if (closed) break;
          idx = buffer.indexOf("\n\n");
        }
      }
    } catch {
      ok = false;
    }

    if (!ok && !errorReported) {
      handlers.onError?.(
        "ADMIN_INSIGHTS_FAILED",
        "The connection dropped while the analyst was answering.",
      );
    } else if (ok && !sawFinal && !errorReported) {
      ok = false;
      handlers.onError?.(
        "ADMIN_INSIGHTS_FAILED",
        "The connection dropped before the analyst finished.",
      );
    }
    return { ok };
  };

  let result = await attempt();
  if (result.retryAuth) {
    const refreshed = await tryRefreshToken();
    if (refreshed) {
      result = await attempt();
    } else {
      handlers.onError?.("AUTH_REQUIRED", "Session expired. Please log in again.");
    }
  }
  return result.ok;
}

