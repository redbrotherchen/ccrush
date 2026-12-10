// crush 的 AskUserQuestion 批次（question_batch_request）。
//
// 与同目录的 AskUserQuestionPanel **不是一回事**：那张走 claude CLI 的
// can_use_tool 通道，答案塞在 updatedInput；这里走 crush 自己的
// POST /v1/workspaces/{id}/questions/answer，答案按题目 id 逐条给。
// 两者的协议、题型（yes_no / single_choice / multi_choice / free_text）都不同，
// 所以不复用组件——硬套只会让两种协议彼此污染。
import { useState } from "react";
import type { CrushQuestionRequest, CrushQuestionResponse } from "../../transport/types";
import { useT } from "../../lib/i18n";
import { Button } from "../common/Button";
import { IconChat } from "../common/Icons";

interface Props {
  question: CrushQuestionRequest;
  onSubmit: (batchId: string, responses: CrushQuestionResponse[]) => void;
  onCancel: (batchId: string) => void;
}

type Draft = { yes?: boolean; selected: string[]; text: string };

function emptyDraft(): Draft {
  return { selected: [], text: "" };
}

export function QuestionPanel({ question, onSubmit, onCancel }: Props) {
  const t = useT();
  const [drafts, setDrafts] = useState<Draft[]>(() => question.questions.map(emptyDraft));
  const [error, setError] = useState<string | null>(null);

  const patch = (index: number, next: Partial<Draft>) => {
    setDrafts((prev) => prev.map((d, i) => (i === index ? { ...d, ...next } : d)));
  };

  const submit = () => {
    const responses: CrushQuestionResponse[] = [];
    for (let i = 0; i < question.questions.length; i++) {
      const q = question.questions[i];
      const d = drafts[i] ?? emptyDraft();
      const res: CrushQuestionResponse = { request_id: q.id };
      switch (q.type) {
        case "yes_no":
          if (d.yes === undefined) {
            setError(t("请回答每一道题", "Please answer every question"));
            return;
          }
          res.yes = d.yes;
          break;
        case "single_choice":
          if (d.selected.length !== 1) {
            setError(t("请为每道题选一项", "Please pick one option for each question"));
            return;
          }
          res.selected_ids = [d.selected[0]];
          break;
        case "multi_choice":
          if (d.selected.length === 0) {
            setError(t("请至少选一项", "Please pick at least one option"));
            return;
          }
          res.selected_ids = d.selected;
          break;
        case "free_text":
          if (!d.text.trim()) {
            setError(t("请填写每一道题", "Please fill in every question"));
            return;
          }
          res.fill_in_text = d.text;
          break;
        default:
          // 未知题型：尽量把已有信息带回去，让 agent 自己判断。
          if (d.selected.length) res.selected_ids = d.selected;
          if (d.text.trim()) res.fill_in_text = d.text;
      }
      responses.push(res);
    }
    setError(null);
    onSubmit(question.request_id, responses);
  };

  return (
    <div className="rounded-xl border border-line bg-panel px-3.5 py-3 shadow-sm">
      <div className="mb-2.5 flex items-center gap-2 text-ink">
        <IconChat size={15} />
        <span className="text-[12.5px] font-medium">
          {question.confirm_title || t("Crush 提了几个问题", "Crush has a few questions")}
        </span>
      </div>
      {question.confirm_description && (
        <p className="mb-3 text-[11.5px] leading-relaxed text-ink-2">{question.confirm_description}</p>
      )}

      <div className="space-y-3">
        {question.questions.map((q, i) => {
          const d = drafts[i] ?? emptyDraft();
          return (
            <div key={q.id || String(i)} className="rounded-lg border border-line/70 bg-well/30 px-3 py-2.5">
              <div className="text-[12px] font-medium text-ink">{q.question}</div>
              {q.description && <div className="mt-0.5 text-[11px] text-ink-2">{q.description}</div>}

              {q.type === "yes_no" && (
                <div className="mt-2 flex gap-2">
                  {[true, false].map((v) => (
                    <Button key={String(v)} size="sm" variant={d.yes === v ? "primary" : "secondary"}
                      onClick={() => patch(i, { yes: v })}>
                      {v ? t("是", "Yes") : t("否", "No")}
                    </Button>
                  ))}
                </div>
              )}

              {(q.type === "single_choice" || q.type === "multi_choice") && (
                <div className="mt-2 space-y-1.5">
                  {(q.choices ?? []).map((c) => {
                    const on = d.selected.includes(c.id);
                    return (
                      <label key={c.id} className="flex cursor-pointer items-start gap-2 text-[11.5px] text-ink-2">
                        <input
                          type={q.type === "single_choice" ? "radio" : "checkbox"}
                          name={`q-${q.id}`}
                          checked={on}
                          onChange={() => {
                            if (q.type === "single_choice") patch(i, { selected: [c.id] });
                            else patch(i, { selected: on ? d.selected.filter((x) => x !== c.id) : [...d.selected, c.id] });
                          }}
                          className="mt-0.5"
                        />
                        <span>
                          <span className="text-ink">{c.label}</span>
                          {c.description && <span className="ml-1 text-ink-2">— {c.description}</span>}
                        </span>
                      </label>
                    );
                  })}
                </div>
              )}

              {q.type === "free_text" && (
                <textarea
                  value={d.text}
                  onChange={(e) => patch(i, { text: e.target.value })}
                  rows={2}
                  className="mt-2 w-full resize-y rounded-md border border-line bg-panel px-2 py-1.5 text-[11.5px] text-ink outline-none focus:border-brand"
                  placeholder={t("输入你的回答…", "Type your answer…")}
                />
              )}
            </div>
          );
        })}
      </div>

      {error && <p className="mt-2 text-[11px] text-danger">{error}</p>}

      <div className="mt-3 flex justify-end gap-2">
        <Button size="sm" variant="ghost" onClick={() => onCancel(question.request_id)}>
          {t("取消", "Cancel")}
        </Button>
        <Button size="sm" variant="primary" onClick={submit}>
          {t("提交答案", "Submit answers")}
        </Button>
      </div>
    </div>
  );
}
