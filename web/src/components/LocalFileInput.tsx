import { forwardRef } from "react";

type Props = {
  accept?: string;
  directory?: boolean;
  label?: string;
  multiple?: boolean;
  onFiles: (files: File[]) => void;
};

export const LocalFileInput = forwardRef<HTMLInputElement, Props>(function LocalFileInput(
  { accept, directory, label, multiple, onFiles }, ref,
) {
  return <input ref={ref} hidden type="file" accept={accept} aria-label={label} multiple={multiple}
    {...(directory ? { webkitdirectory: "" } : {})}
    onChange={event => {
      const files = Array.from(event.currentTarget.files ?? []);
      event.currentTarget.value = "";
      if (files.length) onFiles(files);
    }} />;
});
