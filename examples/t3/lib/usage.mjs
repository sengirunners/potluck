import { poolOffer } from "./capacity.mjs";
import { enabledSizes, selectedSize, sizeLabel } from "./sizes.mjs";
import { estimate, recordTiming } from "./timings.mjs";

export const labels = { potluck: "Potluck", docker: "Docker", boat: "Boat", sengi: "Sengi" };

export function fee(config, provider, minutes) {
  if (provider === "docker" || (provider === "potluck" && config.owned))
    return "$0.00 provider fee";
  if (provider === "sengi")
    return Number.isInteger(minutes)
      ? minutes + " metered min · internal"
      : "Internal · metered minutes";
  return provider === "boat" ? "Paid · see Boat billing" : "Pool rates apply";
}

function duration(seconds) {
  if (seconds < 0.1) return "<0.1s";
  if (seconds < 60) return seconds.toFixed(1) + "s";
  const rounded = Math.round(seconds);
  return Math.floor(rounded / 60) + "m " + (rounded % 60) + "s";
}

export function timingText({ count, last, low, high }) {
  if (!count) return "No history";
  if (count < 3)
    return "last run " + duration(last) + " · " + count + (count === 1 ? " run" : " runs");
  const start = duration(low),
    end = duration(high);
  return (start === end ? "≈" + start : start + "–" + end) + " · " + count + " runs";
}

export async function choices(config, providers, commit) {
  const { poolIdentity, capacity } = providers.includes("potluck") ? await poolOffer(config) : {};
  return Promise.all(
    providers.flatMap((provider) =>
      enabledSizes(config, provider).map(async (size) => {
        const where =
          provider === "potluck"
            ? capacity
            : provider === "docker"
              ? "Local container"
              : provider === "sengi"
                ? "VM"
                : "Cloud sandbox";
        const terms = where + " · " + fee(config, provider);
        const timing = timingText(
          await estimate({ ...config, poolIdentity, size }, provider, commit),
        );
        const label = sizeLabel(provider, size);
        return {
          provider,
          size,
          sizeLabel: label,
          timing,
          terms,
          value: provider === "potluck" ? labels[provider] : labels[provider] + " · " + label,
          // Stock T3 displays just two lines. Put the estimate and charge first.
          description: [timing, fee(config, provider), where].join(" · "),
        };
      }),
    ),
  );
}

export function remember(config, provider, commit, seconds) {
  const size = selectedSize(config, provider, config.size);
  return recordTiming({ ...config, size }, provider, commit, seconds);
}
