(() => {
  if ("serviceWorker" in navigator) {
    window.addEventListener("load", () => {
      navigator.serviceWorker.register("/sw.js").catch(() => {});
    });
  }

  document.addEventListener("click", async (event) => {
    const button = event.target.closest("[data-copy-request]");
    if (!button) return;
    const link = button.parentElement.querySelector('a[href^="mailto:"]');
    const body = new URL(link.href).searchParams.get("body");
    try {
      await navigator.clipboard.writeText(body);
      button.textContent = "Copied";
      setTimeout(() => { button.textContent = "Copy request"; }, 2000);
    } catch {
      // Clipboard access may be unavailable on self-hosted HTTP installations.
      const field = document.createElement("textarea");
      field.readOnly = true;
      field.rows = 9;
      field.value = body;
      field.setAttribute("aria-label", "Select and copy this request for Svila support");
      button.parentElement.after(field);
      button.remove();
      field.focus();
      field.select();
    }
  });

  // Strip Android share_target query parameters from URL bar after server pre-fill.
  if (window.location.pathname === "/" && window.location.search) {
    const params = new URLSearchParams(window.location.search);
    if (params.has("url") || params.has("text") || params.has("title")) {
      window.history.replaceState({}, document.title, "/");
    }
  }

  const swappableErrorStatuses = new Set([400, 401, 404, 409, 422, 500, 502, 503]);

  // Guard OOB swaps when SSE already detached the triggering button, and allow HTMX to swap HTML error fragments.
  document.addEventListener("htmx:beforeSwap", (event) => {
    const detail = event.detail;
    if (!detail) return;
    const status = detail.xhr ? detail.xhr.status : 0;
    const triggerElt = detail.requestConfig ? detail.requestConfig.elt : detail.elt;
    if (status >= 200 && status < 300 && triggerElt && !document.contains(triggerElt)) {
      // SSE already updated the section and detached the clicked button; avoid htmx:oobErrorNoTarget.
      detail.shouldSwap = false;
      return;
    }
    if (swappableErrorStatuses.has(status)) {
      detail.shouldSwap = true;
      detail.isError = false;
    }
  });

  // Clear #transfer-feedback if it references a job card that was deleted or moved out of active transfers.
  const clearStaleTransferFeedback = () => {
    const feedback = document.getElementById("transfer-feedback");
    if (!feedback || !feedback.firstElementChild) return;
    const link = feedback.querySelector('a[href^="#job-"]');
    if (!link) return;
    const targetID = link.getAttribute("href").slice(1);
    const targetEl = document.getElementById(targetID);
    if (!targetEl) {
      feedback.innerHTML = "";
      return;
    }
    const isActiveAlert = feedback.textContent && feedback.textContent.includes("Transfer already in progress");
    if (isActiveAlert && !targetEl.closest("#active-jobs-section")) {
      feedback.innerHTML = "";
    }
  };
  document.addEventListener("htmx:afterSwap", clearStaleTransferFeedback);
  document.addEventListener("htmx:oobAfterSwap", clearStaleTransferFeedback);

  document.addEventListener("transferCreated", () => {
    const urlInput = document.getElementById("svila-url");
    if (urlInput) urlInput.value = "";
    const titleInput = document.getElementById("job-title");
    if (titleInput) titleInput.value = "";
    const feedback = document.getElementById("transfer-feedback");
    if (feedback) feedback.innerHTML = "";
    const recsSlot = document.getElementById("recommendations-slot");
    if (recsSlot && recsSlot.firstElementChild && typeof window.htmx !== "undefined") {
      window.htmx.ajax("GET", "/partials/recommendations", {
        target: "#recommendations-slot",
        swap: "innerHTML",
      });
    }
  });

  document.addEventListener("click", async (event) => {
    const pasteBtn = event.target.closest("[data-paste-target]");
    if (pasteBtn) {
      const input = document.getElementById(pasteBtn.getAttribute("data-paste-target"));
      if (!input) return;
      if (!navigator.clipboard || !navigator.clipboard.readText) {
        input.focus();
        return;
      }
      try {
        const text = (await navigator.clipboard.readText()).trim();
        if (text) {
          input.value = text;
          input.dispatchEvent(new Event("input", { bubbles: true }));
        }
        input.focus();
      } catch (_) {
        input.focus();
      }
      return;
    }

    const clearBtn = event.target.closest("[data-clear-target]");
    if (clearBtn) {
      const input = document.getElementById(clearBtn.getAttribute("data-clear-target"));
      if (!input) return;
      input.value = "";
      input.dispatchEvent(new Event("input", { bubbles: true }));
      input.focus();
      return;
    }

    const toggleBtn = event.target.closest("[data-video-toggle]");
    if (toggleBtn) {
      const jobID = toggleBtn.getAttribute("data-video-toggle");
      const wrap = document.getElementById("job-" + jobID + "-video-wrap");
      const video = document.getElementById("job-" + jobID + "-video");
      if (!wrap || !video) return;

      if (wrap.hidden) {
        if (!video.getAttribute("src") && video.dataset.src) {
          video.src = video.dataset.src;
        }
        wrap.hidden = false;
        toggleBtn.textContent = "Hide preview";
        toggleBtn.setAttribute("aria-expanded", "true");
      } else {
        video.pause();
        wrap.hidden = true;
        toggleBtn.textContent = "Preview MP4";
        toggleBtn.setAttribute("aria-expanded", "false");
        document.dispatchEvent(new CustomEvent("videoPreviewClosed"));
      }
    }
  });

  const initPushSettings = () => {
    const pushRoot = document.getElementById("push-settings");
    if (!pushRoot) return;

    const toggle = document.getElementById("push-enable-toggle");
    const statusText = document.getElementById("push-status-text");
    const deviceCount = document.getElementById("push-device-count");
    const testBtn = document.getElementById("push-test-btn");
    const feedback = document.getElementById("push-feedback");
    const vapidKey = (pushRoot.dataset.vapidPublicKey || "").trim();

    const updateDeviceCount = (count) => {
      if (deviceCount && typeof count === "number" && Number.isFinite(count)) {
        deviceCount.textContent = count + " registered device(s)";
      }
    };

    const showFeedback = (tone, message) => {
      if (!feedback) return;
      feedback.innerHTML = "";
      const box = document.createElement("div");
      box.className = "alert alert-" + tone;
      box.setAttribute("role", "status");
      box.textContent = message;
      feedback.appendChild(box);
    };

    const urlBase64ToUint8Array = (base64String) => {
      const padding = "=".repeat((4 - (base64String.length % 4)) % 4);
      const base64 = (base64String + padding).replace(/-/g, "+").replace(/_/g, "/");
      const rawData = window.atob(base64);
      const output = new Uint8Array(rawData.length);
      for (let i = 0; i < rawData.length; i++) {
        output[i] = rawData.charCodeAt(i);
      }
      return output;
    };

    const supported =
      "serviceWorker" in navigator &&
      "PushManager" in window &&
      "Notification" in window &&
      window.isSecureContext;

    if (!supported || !vapidKey) {
      if (toggle) toggle.disabled = true;
      if (statusText && !supported) {
        statusText.textContent = "Web Push requires HTTPS (or installed mobile PWA).";
      }
    } else if (toggle) {
      navigator.serviceWorker.ready
        .then(async (reg) => {
          const sub = await reg.pushManager.getSubscription();
          if (Notification.permission === "denied") {
            toggle.checked = false;
            if (statusText) statusText.textContent = "Notifications blocked in browser settings.";
          } else if (sub) {
            toggle.checked = true;
            if (statusText) statusText.textContent = "Notifications enabled on this device.";
          } else {
            toggle.checked = false;
          }
        })
        .catch(() => {});

      toggle.addEventListener("change", async () => {
        toggle.disabled = true;
        try {
          if (toggle.checked) {
            let perm = Notification.permission;
            if (perm === "default") {
              perm = await Notification.requestPermission();
            }
            if (perm !== "granted") {
              toggle.checked = false;
              showFeedback("amber", "Notification permission was not granted by the browser.");
              return;
            }

            const reg = await navigator.serviceWorker.ready;
            let sub = await reg.pushManager.getSubscription();
            if (!sub) {
              sub = await reg.pushManager.subscribe({
                userVisibleOnly: true,
                applicationServerKey: urlBase64ToUint8Array(vapidKey),
              });
            }

            const res = await fetch("/api/push/subscribe", {
              method: "POST",
              headers: { "Content-Type": "application/json", Accept: "application/json" },
              body: JSON.stringify(sub.toJSON()),
            });
            const data = await res.json().catch(() => ({}));
            if (!res.ok) {
              throw new Error(data.error || "Failed to save push subscription.");
            }
            updateDeviceCount(data.count);
            if (statusText) statusText.textContent = "Notifications enabled on this device.";
            showFeedback("emerald", "Push notifications enabled for this device.");
          } else {
            const reg = await navigator.serviceWorker.ready;
            const sub = await reg.pushManager.getSubscription();
            if (sub) {
              const res = await fetch("/api/push/unsubscribe", {
                method: "POST",
                headers: { "Content-Type": "application/json", Accept: "application/json" },
                body: JSON.stringify({ endpoint: sub.endpoint }),
              });
              const data = await res.json().catch(() => ({}));
              updateDeviceCount(data.count);
              await sub.unsubscribe();
            }
            if (statusText) statusText.textContent = "Notifications disabled on this device.";
            showFeedback("amber", "Push notifications disabled for this device.");
          }
        } catch (err) {
          toggle.checked = !toggle.checked;
          showFeedback("red", (err && err.message) || "Could not update push subscription.");
        } finally {
          toggle.disabled = false;
        }
      });
    }

    if (testBtn) {
      testBtn.addEventListener("click", async () => {
        testBtn.disabled = true;
        try {
          const res = await fetch("/api/push/test", {
            method: "POST",
            headers: { Accept: "application/json" },
          });
          const data = await res.json().catch(() => ({}));
          if (!res.ok) {
            showFeedback(res.status === 409 ? "amber" : "red", data.error || "Failed to send test notification.");
            return;
          }
          showFeedback("emerald", "Test push sent to " + (data.sent || 1) + " device(s).");
        } catch (_) {
          showFeedback("red", "Network error sending test notification.");
        } finally {
          testBtn.disabled = false;
        }
      });
    }
  };
  initPushSettings();

  // Mobile SSE Watchdog & safe swap guard (protects active <video> playback and focused edit forms).
  const liveRoot = document.getElementById("transfers-live");
  if (!liveRoot) return;

  let lastSSEActivity = Date.now();
  let lastRecsCheck = Date.now();
  let activeSource = null;
  let pendingSync = false;
  let syncInFlight = false;
  let recsInFlight = false;
  const boundSources = new WeakSet();

  const syncRecommendations = (force) => {
    if (typeof window.htmx === "undefined") return;
    const slot = document.getElementById("recommendations-slot");
    if (!slot || slot.dataset.recommendationsEnabled !== "1") return;
    if (recsInFlight) return;
    const now = Date.now();
    if (!force && now - lastRecsCheck < 20000) return;
    lastRecsCheck = now;
    recsInFlight = true;
    Promise.resolve(
      window.htmx.ajax("GET", "/partials/recommendations", {
        target: "#recommendations-slot",
        swap: "innerHTML",
      })
    ).finally(() => {
      recsInFlight = false;
    });
  };

  const markActivity = () => {
    lastSSEActivity = Date.now();
  };

  const hasProtectedInteraction = (scope) => {
    if (!scope || typeof scope.querySelector !== "function") return false;
    const wraps = scope.querySelectorAll(".video-preview-wrap");
    for (const w of wraps) {
      if (!w.hidden) {
        return true;
      }
    }
    const videos = scope.querySelectorAll("video");
    for (const v of videos) {
      if (!v.paused && !v.ended) {
        return true;
      }
    }
    const activeEl = document.activeElement;
    if (activeEl && scope.contains(activeEl) && activeEl.closest(".job-drawer form")) {
      if (activeEl.matches("input, textarea, select")) {
        return true;
      }
    }
    return false;
  };

  const syncJobs = () => {
    if (typeof window.htmx === "undefined") return;
    if (hasProtectedInteraction(liveRoot)) {
      pendingSync = true;
      return;
    }
    if (syncInFlight) return;
    pendingSync = false;
    syncInFlight = true;
    Promise.resolve(
      window.htmx.ajax("GET", "/partials/jobs", {
        target: "#transfers-live",
        swap: "none",
      })
    ).finally(() => {
      syncInFlight = false;
    });
  };

  const reconnectSSE = () => {
    if (typeof window.htmx === "undefined") return;
    window.htmx.trigger(liveRoot, "htmx:beforeCleanupElement");
    liveRoot.setAttribute("sse-connect", "/api/events?t=" + Date.now());
    window.htmx.process(liveRoot);
  };

  liveRoot.addEventListener("htmx:sseOpen", (event) => {
    markActivity();
    const src = event.detail && event.detail.source;
    if (src) {
      activeSource = src;
      if (!boundSources.has(src)) {
        boundSources.add(src);
        src.addEventListener("ping", markActivity);
      }
    }
  });

  liveRoot.addEventListener("htmx:sseMessage", () => {
    markActivity();
    clearStaleTransferFeedback();
  });

  liveRoot.addEventListener("htmx:sseError", (event) => {
    const src = event.detail && event.detail.source;
    if (src) activeSource = src;
  });

  liveRoot.addEventListener("htmx:sseBeforeMessage", (event) => {
    markActivity();
    const target = event.target;
    if (hasProtectedInteraction(target)) {
      event.preventDefault();
      pendingSync = true;
    }
  });

  const flushPendingIfIdle = () => {
    if (!pendingSync) return;
    if (!hasProtectedInteraction(liveRoot)) {
      syncJobs();
    }
  };

  document.addEventListener("videoPreviewClosed", flushPendingIfIdle);
  liveRoot.addEventListener("ended", flushPendingIfIdle, true);
  liveRoot.addEventListener("focusout", () => {
    window.setTimeout(flushPendingIfIdle, 80);
  }, true);

  const isSSEStale = (maxAgeMs) =>
    Date.now() - lastSSEActivity > maxAgeMs || (activeSource && activeSource.readyState === EventSource.CLOSED);

  window.setInterval(() => {
    if (document.visibilityState !== "visible") return;
    if (isSSEStale(45000)) {
      reconnectSSE();
      syncJobs();
    }
  }, 10000);

  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "visible") {
      syncJobs();
      syncRecommendations(false);
      if (isSSEStale(25000)) {
        reconnectSSE();
      }
    }
  });

  window.addEventListener("online", () => {
    syncJobs();
    syncRecommendations(false);
    reconnectSSE();
  });

  window.addEventListener("pageshow", (event) => {
    if (event.persisted) {
      syncJobs();
      syncRecommendations(false);
      reconnectSSE();
    }
  });
})();
