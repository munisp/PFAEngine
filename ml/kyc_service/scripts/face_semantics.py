"""Wave 30 direct face-model semantics (honest numbers, no claims).

Runs YuNet / SFace / MiniFASNet DIRECTLY on the committed fixtures and
appends the results to docs-live-transcript.txt. Synthetic PIL frames are
NOT faces, so this cannot prove anti-spoofing or face matching — it records
what the models actually output:

  * YuNet detection counts on every fixture (expected: none on text docs,
    honest report on the texture frame)
  * SFace embedding STABILITY: same image twice -> cosine ~ 1.0 (asserted);
    image vs horizontal flip / noise -> reported as-is
  * MiniFASNet V1SE+V2 ensemble probs on blank / noise / texture frames,
    reported as-is
  * per-model inference timings (ms)
"""
import json
import os
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
SVC = os.path.dirname(HERE)
FIX = os.path.join(SVC, "tests", "fixtures")
WEIGHTS = os.path.join(SVC, "weights")
TRANSCRIPT = os.path.join(SVC, "docs-live-transcript.txt")

LINES = []


def log(line=""):
    print(line, flush=True)
    LINES.append(line)


def main():
    import cv2
    import numpy as np
    import onnxruntime as ort

    log("")
    log("=" * 78)
    log("DIRECT FACE-MODEL SEMANTICS — " + time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()))
    log("(synthetic fixtures: numbers reported honestly; no spoof/match claims)")
    log("=" * 78)

    det = cv2.FaceDetectorYN.create(
        os.path.join(WEIGHTS, "face_detection_yunet_2023mar.onnx"), "", (320, 320))
    rec = cv2.FaceRecognizerSF.create(
        os.path.join(WEIGHTS, "face_recognition_sface_2021dec.onnx"), "")

    frames = {}
    for name in ("nin_slip_a", "nin_slip_b", "face_blank", "face_noise", "face_texture"):
        img = cv2.imread(os.path.join(FIX, name + ".png"))
        frames[name] = img
        h, w = img.shape[:2]
        det.setInputSize((w, h))
        t0 = time.time()
        _, faces = det.detect(img)
        ms = (time.time() - t0) * 1000
        n = 0 if faces is None else len(faces)
        scores = [] if faces is None else [round(float(f[-1]), 3) for f in faces]
        log(f"[yunet] {name}: {n} face(s) detected scores={scores} detect_ms={ms:.1f}")

    # ---- SFace embedding stability (feed fixed 112x112 aligned-size crops)
    def feat(img):
        crop = cv2.resize(img, (112, 112))
        t0 = time.time()
        f = rec.feature(crop)
        return f, (time.time() - t0) * 1000

    def cos(a, b):
        a = a.flatten().astype("float64")
        b = b.flatten().astype("float64")
        return float(a @ b / (np.linalg.norm(a) * np.linalg.norm(b)))

    tex = frames["face_texture"]
    f1, ms1 = feat(tex)
    f2, ms2 = feat(tex)
    same = cos(f1, f2)
    flip = cos(f1, feat(cv2.flip(tex, 1))[0])
    noise = cos(f1, feat(frames["face_noise"])[0])
    blank = cos(f1, feat(frames["face_blank"])[0])
    log(f"[sface] same-image cosine = {same:.6f} (assert ~1.0)")
    log(f"[sface] vs horizontal flip = {flip:.6f}  (reported as-is)")
    log(f"[sface] vs noise frame     = {noise:.6f}  (reported as-is)")
    log(f"[sface] vs blank frame     = {blank:.6f}  (reported as-is)")
    log(f"[sface] feature_ms = {ms1:.1f} / {ms2:.1f}")
    assert same > 0.9999, "SFace same-image embedding not stable!"

    # ---- MiniFASNet ensemble on whole frames (no face box: full-frame crop)
    nets = []
    for name, scale in (("MiniFASNetV2.onnx", 2.7), ("MiniFASNetV1SE.onnx", 4.0)):
        nets.append((name, ort.InferenceSession(
            os.path.join(WEIGHTS, name), providers=["CPUExecutionProvider"]), scale))
    for fname, img in frames.items():
        if not fname.startswith("face_"):
            continue
        probs_sum = np.zeros(3)
        t0 = time.time()
        for _, sess, scale in nets:
            crop = cv2.resize(img, (80, 80)).astype(np.float32) / 255.0
            crop = crop.transpose(2, 0, 1)[None, ...]
            out = sess.run(None, {sess.get_inputs()[0].name: crop})[0][0]
            e = np.exp(out - out.max())
            probs_sum += e / e.sum()
        ms = (time.time() - t0) * 1000
        probs = probs_sum / len(nets)
        log(f"[minifasnet] {fname}: probs[spoof1,real,spoof2]="
            f"[{probs[0]:.4f},{probs[1]:.4f},{probs[2]:.4f}] "
            f"label={'real' if probs.argmax()==1 else 'spoof'} infer_ms={ms:.1f}")
    log("")
    log("NOTE: synthetic frames are not faces; these numbers characterise model")
    log("behaviour on out-of-distribution input only. Spoof detection itself")
    log("must be validated on real attack media (ops acceptance test).")

    with open(TRANSCRIPT, "a") as f:
        f.write("\n".join(LINES) + "\n")
    print(f"appended to {TRANSCRIPT}")


if __name__ == "__main__":
    main()
