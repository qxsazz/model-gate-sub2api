import { beforeEach, expect, mock, test } from "bun:test";

let status: Record<string, unknown>;
let created: Record<string, unknown>;
const calls: string[] = [];
const axios = {
    async post(path: string, body: Record<string, unknown>) {
        calls.push(path);
        created = body;
        return { data: { id: "other", request_id: "task-1" } };
    },
    async get(path: string) {
        calls.push(path);
        return { data: path.endsWith("/content") ? new Blob(["video"], { type: "video/mp4" }) : status };
    },
    isCancel: () => false,
    isAxiosError: () => false,
};
mock.module("axios", () => ({ default: axios }));
mock.module("@/i18n", () => ({ default: { t: (k: string) => k } }));
mock.module("@/services/file-storage", () => ({ getMediaBlob: mock(), resolveMediaUrl: mock(), uploadMediaFile: mock() }));
mock.module("@/services/image-storage", () => ({ imageToDataUrl: async () => "data:image/png;base64,AAAA" }));
mock.module("@/services/api/model-plugin", () => ({ runModelPlugin: mock() }));
mock.module("@/lib/image-utils", () => ({ dataUrlToFile: mock(), readFileAsDataUrl: mock() }));
mock.module("@/stores/use-config-store", () => ({
    modelOptionName: (key: string) => key.split("::").pop(),
    buildApiUrl: (base: string, path: string) => base + path,
    resolveModelScript: () => null,
    boolConfig: mock(),
    withLocalProxy: mock(),
    resolveModelRequestConfig: (config: unknown) => config,
}));
const { createVideoGenerationTask, pollVideoGenerationTask } = await import("../src/services/api/video");
const config = { model: "10::grok-imagine-video", baseUrl: "/gateway/10", apiKey: "test", vquality: "720", size: "1:1", videoSeconds: "6" };
beforeEach(() => { calls.length = 0; });

test("canvas sends exactly one resolution suffix and preserves the selected ratio", async () => {
    for (const vquality of ["480", "720", "720p", "auto", "low"]) {
        const task = await createVideoGenerationTask({ ...config, vquality }, "test");
        expect(task.id).toBe("task-1");
        expect(created).toEqual({ model: "grok-imagine-video", prompt: "test", duration: 6, aspect_ratio: "1:1", resolution: ["480", "low"].includes(vquality) ? "480p" : "720p" });
    }
});

test("Grok model limits apply to persisted settings, without clamping other providers", async () => {
    for (const [model, seconds, resolution, duration] of [
        ["10::grok-imagine-video", "30", "720p", 15],
        ["grok/grok-video-1.5", "1", "1080p", 1],
        ["grok-imagine-video-1.5", "6", "1080p", 6],
        ["other-video", "30", "1080p", 30],
    ] as const) {
        await createVideoGenerationTask({ ...config, model, vquality: "1080p", videoSeconds: seconds }, "test");
        expect(created.resolution).toBe(resolution);
        expect(created.duration).toBe(duration);
    }
});

test("test-connection preset with first frame creates a single task and polls it", async () => {
    const task = await createVideoGenerationTask({ ...config, vquality: "480", size: "16:9" }, "test", [{}]);
    expect(created).toMatchObject({ duration: 6, resolution: "480p", aspect_ratio: "16:9", image: { url: "data:image/png;base64,AAAA" } });
    status = { status: "processing" };
    expect((await pollVideoGenerationTask(config, task)).status).toBe("pending");
    for (const s of ["done", "completed", "SUCCEEDED", " success "]) {
        status = { status: s };
        expect((await pollVideoGenerationTask(config, task)).status).toBe("completed");
        expect(calls.at(-1)).toBe("/gateway/10/videos/task-1/content");
    }
    expect(calls.filter(p => p.endsWith("/generations"))).toHaveLength(1);
});

test("terminal failures take precedence over URLs and pending results do not trigger downloads", async () => {
    const task = await createVideoGenerationTask(config, "test");
    for (const s of ["failed", "error", "expired", "cancelled", "canceled"]) {
        status = { status: s, url: "https://invalid.example", error: { message: "bad input" } };
        expect(await pollVideoGenerationTask(config, task)).toEqual({ status: "failed", error: "bad input" });
    }
    status = { status: "pending", url: "https://invalid.example" };
    expect((await pollVideoGenerationTask(config, task)).status).toBe("pending");
    expect(calls.filter(p => p.endsWith("/content"))).toHaveLength(0);
});
