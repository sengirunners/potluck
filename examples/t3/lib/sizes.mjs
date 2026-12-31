// The first size is the original budget for an unqualified run, including schedules.
// Enabling extra sizes only adds explicit choices. It cannot raise that default.
const machines = {
  potluck: { pool: "Linux pool" },
  docker: { "1cpu": "1 CPU", "2cpu": "2 CPUs" },
  sengi: { "standard-2": "2 vCPU", "standard-4": "4 vCPU", "standard-8": "8 vCPU" },
  boat: { small: "2 vCPU", default: "4 vCPU", large: "8 vCPU", xlarge: "16 vCPU" },
};

export function supportedSizes(provider) {
  if (!Object.hasOwn(machines, provider)) throw new Error("Unknown provider");
  return Object.keys(machines[provider]);
}

export function sizeLabel(provider, size) {
  if (!supportedSizes(provider).includes(size)) throw new Error("Unknown compute size");
  return machines[provider][size];
}

export function enabledSizes(config, provider) {
  const supported = supportedSizes(provider);
  const setting = config.sizes?.[provider];
  if (!setting) return supported.slice(0, 1);
  const allowed = setting.split(",").map((s) => s.trim());
  if (allowed.some((s) => !supported.includes(s)) || !allowed.includes(supported[0]))
    throw new Error("Expected supported " + provider + " sizes including " + supported[0]);
  return supported.filter((s) => allowed.includes(s));
}

export function selectedSize(config, provider, requested) {
  const enabled = enabledSizes(config, provider);
  if (requested === undefined) return enabled[0];
  if (!enabled.includes(requested)) throw new Error("Choose an enabled size for this provider");
  return requested;
}
