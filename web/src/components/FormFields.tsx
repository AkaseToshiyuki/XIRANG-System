import type { ComponentPropsWithoutRef } from "react";

type StringField = { label: string; value: string; set: (value: string) => void };
type NativeField<T extends "input" | "textarea"> = StringField &
  Omit<ComponentPropsWithoutRef<T>, "value" | "onChange" | "children" | "defaultValue">;

export function TextField({ label, set, type = "text", ...input }: NativeField<"input">) {
  return <label><span>{label}</span><input {...input} type={type} onChange={event => set(event.target.value)} /></label>;
}

export function TextAreaField({ label, set, ...area }: NativeField<"textarea">) {
  return <label><span>{label}</span><textarea {...area} onChange={event => set(event.target.value)} /></label>;
}

export function NumberField({ min = 0, step = 1, ...input }: Omit<NativeField<"input">, "type">) {
  return <TextField required min={min} step={step} {...input} type="number" />;
}
