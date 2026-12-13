import type { Language } from "./preferences";
import type { JobTemplate } from "../api/contracts";

// A job template's name and description live in the control-plane database, so
// the console cannot translate them the way it translates its own copy. The
// built-in templates are the exception worth handling: XIRANG ships them
// itself, under names that internal/jobtemplate/builtins.go and this table both
// know, so they can be presented in the reader's language from a lookup keyed
// on the canonical English name.
//
// Anything an administrator wrote is shown exactly as written. A cluster's own
// templates carry whatever language their author chose, and guessing at a
// translation for them would be worse than leaving them alone.
//
// `en` is the description builtins.go publishes. It is here so an administrator
// who rewrites a built-in's description keeps their text instead of having the
// shipped translation put back over it.
type BuiltinTemplate = { en: string; zh: { name: string; description: string } };

const BUILTIN_TEMPLATES: Record<string, BuiltinTemplate> = {
  "CPU pi calculation": {
    en: "Runs the Leibniz series across 4 parallel AWK processes and checks the value of pi. Adjust the last two arg lines to change the process count and the iterations per process.",
    zh: {
      name: "CPU 圆周率计算",
      description: "使用 4 个并行 AWK 计算进程执行 Leibniz 级数并校验圆周率结果；可修改最后两个 arg 调整进程数和每进程迭代次数。",
    },
  },
};

/** The template name to display, translated when XIRANG shipped the template. */
export function templateName(template: JobTemplate, language: Language): string {
  const builtin = BUILTIN_TEMPLATES[template.name.trim()];
  return builtin && language === "zh" ? builtin.zh.name : template.name;
}

/** The template description to display, under the same rule. */
export function templateDescription(template: JobTemplate, language: Language): string {
  const description = template.description ?? "";
  const builtin = BUILTIN_TEMPLATES[template.name.trim()];
  if (!builtin || language !== "zh") return description;
  // An administrator who rewrote the description owns it now.
  return description.trim() === builtin.en.trim() ? builtin.zh.description : description;
}
