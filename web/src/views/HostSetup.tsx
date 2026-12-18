import { useState } from "preact/hooks";
import { api, type UIPrefs } from "../api";
import { tr, type Lang } from "../i18n";

interface Props {
  lang: Lang;
  prefs: UIPrefs | null;
  account?: string;
  onNotify: (text: string) => void;
}

export function HostSetup({ lang, prefs, account, onNotify }: Props) {
  const [fallback, setFallback] = useState("");
  const cli = prefs?.cliPath;
  const folder = prefs?.hostSkillDir;
  const copy = async (text: string) => {
    try {
      await navigator.clipboard.writeText(text);
      setFallback("");
      onNotify(tr(lang, "Copied. Paste into your local agent.", "\u5df2\u590d\u5236\uff0c\u8bf7\u7c98\u8d34\u7ed9\u672c\u5730\u4e3b Agent\u3002"));
    } catch {
      setFallback(text);
    }
  };
  const open = async () => {
    try {
      await api("POST", "/api/system/open-dir", { target: "host-skill" });
    } catch {
      onNotify(tr(lang, "Cannot open the folder. Check the extracted package.", "\u65e0\u6cd5\u6253\u5f00\u6280\u80fd\u76ee\u5f55\uff0c\u8bf7\u68c0\u67e5\u4fbf\u643a\u5305\u662f\u5426\u5b8c\u6574\u89e3\u538b\u3002"));
    }
  };
  const pin = account ? ` --account ${JSON.stringify(account)}` : "";
  const preview = tr(lang,
    `Use the WebNeon CLI at "${cli}". In an approved shareable workspace, check doctor --ready --preset review${pin}, then run --dry-run --preset review${pin} with the task 'Review README.md'. Confirm the account, root, readOnly=true and context.agentsMd=false. Stop without submitting a task or sending any message.`,
    `\u4f7f\u7528 WebNeon CLI "${cli}"\u3002\u5728\u5141\u8bb8\u5206\u4eab\u7684\u5de5\u4f5c\u533a\u6267\u884c doctor --ready --preset review${pin}\uff0c\u901a\u8fc7\u540e\u7528 run --dry-run --preset review${pin} \u9884\u89c8\u201c\u5ba1\u67e5 README.md\u201d\u3002\u6838\u5bf9\u8d26\u53f7\u3001\u5de5\u4f5c\u533a\u3001readOnly=true \u548c context.agentsMd=false\u3002\u5230\u6b64\u505c\u6b62\uff0c\u4e0d\u63d0\u4ea4\u4efb\u52a1\uff0c\u4e0d\u53d1\u9001\u6d88\u606f\u3002`);
  const install = tr(lang,
    `Register the complete webneon folder "${folder}" including references in your own skill directory. Stop if it already exists. Do not mount it in WebNeon. Refresh the catalog, confirm webneon is listed or explain how to reload. `,
    `\u8bf7\u5728\u4f60\u81ea\u5df1\u7684\u6280\u80fd\u76ee\u5f55\u4e2d\u6ce8\u518c\u5b8c\u6574\u7684 webneon \u6587\u4ef6\u5939 "${folder}"\uff0c\u5305\u62ec references\u3002\u5df2\u5b58\u5728\u65f6\u505c\u6b62\uff0c\u4e0d\u8986\u76d6\u3002\u4e0d\u8981\u6302\u8f7d\u5230 WebNeon\u3002\u5237\u65b0\u6280\u80fd\u5217\u8868\uff0c\u786e\u8ba4\u53ef\u53d1\u73b0 webneon\uff0c\u6216\u8bf4\u660e\u91cd\u8f7d\u65b9\u6cd5\u3002`) + preview;
  return <section class="setup-guide">
    <strong>{tr(lang, "3. Connect your local agent", "3. \u63a5\u5165\u672c\u5730\u4e3b Agent")}</strong>
    <p>{tr(lang, "Paste the setup instructions into your local agent. After it finds webneon, ask for a preview. Neither button sends a task. Paths and the account ID are included. Review before sharing.", "\u628a\u63a5\u5165\u6307\u4ee4\u7c98\u8d34\u7ed9\u672c\u5730\u4e3b Agent\u3002\u786e\u8ba4\u5b83\u80fd\u627e\u5230 webneon\uff0c\u5e76\u8fd4\u56de\u53ea\u8bfb\u9884\u89c8\u3002\u6309\u94ae\u53ea\u590d\u5236\u6587\u672c\uff0c\u5305\u542b\u672c\u673a\u8def\u5f84\u548c\u8d26\u53f7 ID\uff0c\u7c98\u8d34\u524d\u8bf7\u6838\u5bf9\u3002")}</p>
    {prefs && (!cli || !folder) && <p role="alert">{tr(lang, "Extract the full Windows ZIP with bin and host-skills together.", "\u7f3a\u5c11 CLI \u6216\u6280\u80fd\u6587\u4ef6\uff0c\u8bf7\u5b8c\u6574\u89e3\u538b Windows \u5305\uff0c\u4fdd\u7559 bin \u4e0e host-skills\u3002")}</p>}
    <div class="form-row">
      <button class="btn primary" disabled={!folder || !cli} onClick={() => copy(install)}>{tr(lang, "Copy setup instructions", "\u590d\u5236\u4e3b Agent \u63a5\u5165\u6307\u4ee4")}</button>
      <button class="btn" disabled={!folder} onClick={open}>{tr(lang, "Open skill folder", "\u6253\u5f00 Skill \u6587\u4ef6\u5939")}</button>
      <button class="btn" disabled={!cli} onClick={() => cli && copy(cli)}>{tr(lang, "Copy CLI path", "\u590d\u5236 CLI \u7edd\u5bf9\u8def\u5f84")}</button>
      <button class="btn" disabled={!cli || !account} onClick={() => copy(preview)}>{tr(lang, "Copy preview request", "\u590d\u5236\u9996\u6b21\u9884\u89c8\u6307\u4ee4")}</button>
    </div>
    {fallback && <label>{tr(lang, "Clipboard unavailable. Copy manually:", "\u526a\u8d34\u677f\u4e0d\u53ef\u7528\uff0c\u8bf7\u624b\u52a8\u590d\u5236\uff1a")}<textarea class="input" readOnly rows={5} style="width:100%" value={fallback} onFocus={e => e.currentTarget.select()} /></label>}
    <details>
      <summary>{tr(lang, "First real task · sends data to Neon", "\u9996\u6b21\u771f\u5b9e\u59d4\u6d3e\u793a\u4f8b · \u4f1a\u5411 Neon \u53d1\u9001\u6570\u636e")}</summary>
      <p>{tr(lang, "After preview, use an isolated workspace containing only shareable files. Paste this only when you want to send a real task:", "\u9884\u89c8\u901a\u8fc7\u540e\uff0c\u8bf7\u4f7f\u7528\u53ea\u542b\u53ef\u5206\u4eab\u6587\u4ef6\u7684\u72ec\u7acb\u5de5\u4f5c\u533a\u3002\u786e\u8ba4\u8981\u771f\u5b9e\u6d3e\u5355\u65f6\uff0c\u518d\u628a\u4e0b\u9762\u8fd9\u53e5\u8bdd\u4ea4\u7ed9\u4e3b Agent\uff1a")}</p>
      <blockquote>{tr(lang, "Delegate one read-only review of README.md through WebNeon. Verify each reported setup issue against the file and cite lines. Do not change files.", "\u901a\u8fc7 WebNeon \u59d4\u6d3e\u4e00\u6b21 README.md \u53ea\u8bfb\u5ba1\u67e5\uff0c\u68c0\u67e5\u5b89\u88c5\u6b65\u9aa4\u7684\u9057\u6f0f\u3002\u8bf7\u9010\u9879\u590d\u6838\u5e76\u7ed9\u51fa\u884c\u53f7\uff0c\u4e0d\u4fee\u6539\u6587\u4ef6\u3002")}</blockquote>
    </details>
  </section>;
}
