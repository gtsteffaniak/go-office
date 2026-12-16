type Packet = {
  type: string;
  ParagraphId?: string;
  usrWords: string[];
  usrLang?: number[];
  usrCorrect?: boolean[];
};

export type SpellWorker = {
  command: (request: Packet) => void;
  oncommand: (response: Packet) => void;
};

/** Must be self-contained: Playwright serializes this into the editor frame. */
export function waitForLiveDictionary(
  target: Element | SpellWorker,
  { probeId, language, control, misspelling, timeoutMs }: {
    probeId: string; language: number; control: string; misspelling: string; timeoutMs: number;
  },
): Promise<void> {
  const worker = "command" in target ? target : (window as {
    Asc?: { editor?: { SpellCheckApi?: { worker?: SpellWorker } } };
  }).Asc?.editor?.SpellCheckApi?.worker;
  if (!worker) return Promise.reject(new Error("Spellcheck worker transport disappeared before probing"));

  return new Promise((resolve, reject) => {
    const previous = worker.oncommand;
    const finish = (error?: Error) => {
      clearTimeout(timer);
      // Do not undo a separate observer installed by the editor in the meantime.
      if (worker.oncommand === observe) worker.oncommand = previous;
      if (error) reject(error);
      else resolve();
    };
    const observe = (response: Packet) => {
      if (response?.ParagraphId !== probeId || response.type !== "spell") {
        previous.call(worker, response);
        return;
      }
      const [known, wrong] = response.usrCorrect ?? [];
      if (response.usrWords?.[0] !== control || response.usrWords?.[1] !== misspelling ||
          known !== true || wrong !== false) {
        finish(new Error("Spellcheck worker answered, but the en-US control words were not classified correctly"));
        return;
      }
      finish();
    };
    const timer = setTimeout(() => finish(new Error(
      "Spellcheck worker did not answer the en-US dictionary probe before the deadline",
    )), timeoutMs);
    worker.oncommand = observe;
    try {
      worker.command({
        type: "spell", ParagraphId: probeId,
        usrWords: [control, misspelling], usrLang: [language, language],
      });
    } catch (error) {
      finish(new Error("Spellcheck worker rejected the dictionary probe", { cause: error }));
    }
  });
}
