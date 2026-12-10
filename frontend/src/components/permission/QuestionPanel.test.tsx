import { describe, expect, it, vi } from "vitest";
import { render, screen, fireEvent } from "@testing-library/react";
import { QuestionPanel } from "./QuestionPanel";
import type { CrushQuestionRequest } from "../../transport/types";

const base: CrushQuestionRequest = {
  request_id: "batch-1",
  questions: [
    { id: "q1", type: "single_choice", question: "选一个", choices: [
      { id: "a", label: "甲" }, { id: "b", label: "乙" },
    ] },
    { id: "q2", type: "free_text", question: "补充说明" },
  ],
};

describe("QuestionPanel（crush question_batch）", () => {
  it("渲染题目与选项，提交按题型产出答案", () => {
    const onSubmit = vi.fn();
    render(<QuestionPanel question={base} onSubmit={onSubmit} onCancel={vi.fn()} />);
    expect(screen.getByText("选一个")).toBeTruthy();
    fireEvent.click(screen.getByLabelText("甲"));
    fireEvent.change(screen.getByPlaceholderText("输入你的回答…"), { target: { value: "因为如此" } });
    fireEvent.click(screen.getByText("提交答案"));
    expect(onSubmit).toHaveBeenCalledWith("batch-1", [
      { request_id: "q1", selected_ids: ["a"] },
      { request_id: "q2", fill_in_text: "因为如此" },
    ]);
  });

  it("未答完时不提交并提示", () => {
    const onSubmit = vi.fn();
    render(<QuestionPanel question={base} onSubmit={onSubmit} onCancel={vi.fn()} />);
    fireEvent.click(screen.getByText("提交答案"));
    expect(onSubmit).not.toHaveBeenCalled();
    expect(screen.getByText(/请为每道题选一项/)).toBeTruthy();
  });

  it("取消走独立回调", () => {
    const onCancel = vi.fn();
    render(<QuestionPanel question={base} onSubmit={vi.fn()} onCancel={onCancel} />);
    fireEvent.click(screen.getByText("取消"));
    expect(onCancel).toHaveBeenCalledWith("batch-1");
  });
});
