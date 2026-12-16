import { test, expect } from "../test-setup";
import { warmDemoFile, waitForEditorInteractive, waitForEditorReady } from "../editor";
import {
  REPO_ROOT,
  sampleExists,
  samplesForTier,
  type SampleFile,
} from "../samples";

const maxTier = Number(process.env.PLAYWRIGHT_SAMPLE_TIER ?? "3") as 1 | 2 | 3;

const STATUS_OK_TIMEOUT = 8_000;

test.describe.configure({ mode: "parallel" });

async function assertEditorOpens(page: import("@playwright/test").Page, sample: SampleFile) {
  const font404s: string[] = [];
  page.on("response", (res) => {
    const url = res.url();
    if (url.includes("/fonts/") && res.status() === 404) {
      font404s.push(url);
    }
  });

  // Warm server-side before navigation so in-page warm returns quickly under parallel load.
  await warmDemoFile(page.request, sample.path);

  await page.goto(`/demo/view?file=${encodeURIComponent(sample.path)}`);

  await expect(page.locator("#sample-path")).toContainText(sample.path.split("/").pop()!);
  await expect(page.locator("#status")).not.toContainText(/^Error:/, {
    timeout: STATUS_OK_TIMEOUT,
  });

  await waitForEditorReady(page, sample.editor);

  expect(font404s, `font 404s: ${font404s.join(", ")}`).toHaveLength(0);
  await expect(page.locator("#status")).not.toContainText(/fonts are not loaded/i);
}

for (const sample of samplesForTier(maxTier)) {
  test(`opens ${sample.path} (${sample.editor})`, async ({ page, forkEditorSample }) => {
    if (!sampleExists(sample.path)) {
      throw new Error(
        `missing sample ${sample.path} — commit it under ${REPO_ROOT}/sample-files/ (see make check-sample-matrix)`,
      );
    }
    // The demo opens an editor even when this test does not modify the file.
    // Give each test its own document key rather than competing for a writer.
    await assertEditorOpens(page, { ...sample, path: forkEditorSample(sample.path) });
  });
}

test("a second editor sees a refusal without disconnecting the first editor", async ({
  page, browser, forkEditorSample,
}) => {
  const file = forkEditorSample("sample-files/sample.docx");
  await assertEditorOpens(page, { path: file, tier: 1, editor: "word" });
  const challenger = await browser.newContext();
  try {
    const second = await challenger.newPage();
    // This is the only local suite that deliberately opens the same document
    // key twice. Assert both the actual server refusal and the editor's UI.
    const refused = second.waitForResponse(async (response) => {
      const url = new URL(response.url());
      if (response.request().method() !== "GET" ||
          !url.pathname.includes("/doc/") || url.searchParams.get("transport") !== "polling") {
        return false;
      }
      const body = await response.text().catch(() => "");
      return body.split("\x1e").some((packet) => {
        if (!packet.startsWith("44")) return false;
        try {
          const error = JSON.parse(packet.slice(2)) as { data?: { code?: number } };
          return error.data?.code === 4004;
        } catch {
          return false;
        }
      });
    });
    const [, denial] = await Promise.all([second.goto(page.url()), refused]);
    expect(await denial.text()).toContain("already has an active editor");
    const status = second.locator("#status");
    await expect(status).toHaveText(/^Error: +\S/);
    await expect(status).not.toHaveText("Error: [object Object]");
    await waitForEditorInteractive(page, "word");
  } finally {
    await challenger.close();
  }
});
