"""Face-model semantics tests (Wave 30) — honest, no spoof claims.

Runs YuNet / SFace / MiniFASNet directly on the committed synthetic
fixtures. What is ASSERTED vs merely REPORTED:

  * SFace same-image-twice embedding cosine ~ 1.0      -> ASSERTED (stability)
  * YuNet finds no faces on the synthetic text docs    -> ASSERTED (expected)
  * flip/noise cosines, MiniFASNet probs on synthetic
    frames                                                -> REPORTED as-is
      (synthetic frames are out-of-distribution; they cannot prove spoof
       detection — real attack media is an ops acceptance test)

Runs on pylib alone (cv2 + onnxruntime); skips cleanly if unavailable.
Run: python -m unittest ml/kyc_service/tests/test_face_semantics.py -v
"""
import os
import sys
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

try:
    import cv2
    import numpy as np
    import onnxruntime as ort
    HAVE = True
except ImportError:
    HAVE = False

SVC = os.path.join(os.path.dirname(__file__), "..")
FIX = os.path.join(SVC, "tests", "fixtures")
WEIGHTS = os.path.join(SVC, "weights")


@unittest.skipUnless(HAVE, "cv2/onnxruntime not available")
class TestFaceSemantics(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.det = cv2.FaceDetectorYN.create(
            os.path.join(WEIGHTS, "face_detection_yunet_2023mar.onnx"), "", (320, 320))
        cls.rec = cv2.FaceRecognizerSF.create(
            os.path.join(WEIGHTS, "face_recognition_sface_2021dec.onnx"), "")

    def _detect(self, name):
        img = cv2.imread(os.path.join(FIX, name))
        h, w = img.shape[:2]
        self.det.setInputSize((w, h))
        _, faces = self.det.detect(img)
        return [] if faces is None else faces.tolist()

    def _feat(self, img):
        return self.rec.feature(cv2.resize(img, (112, 112))).flatten().astype("float64")

    @staticmethod
    def _cos(a, b):
        return float(a @ b / (np.linalg.norm(a) * np.linalg.norm(b)))

    def test_yunet_finds_no_faces_on_text_documents(self):
        for name in ("nin_slip_a.png", "nin_slip_b.png", "face_blank.png"):
            self.assertEqual(self._detect(name), [],
                             f"unexpected face detection in {name}")

    def test_yunet_on_texture_frame_reported_honestly(self):
        faces = self._detect("face_texture.png")
        print(f"\n[honest] YuNet on synthetic texture frame: {faces}")

    def test_sface_embedding_stability_same_image(self):
        img = cv2.imread(os.path.join(FIX, "face_texture.png"))
        c = self._cos(self._feat(img), self._feat(img))
        self.assertGreater(c, 0.9999)

    def test_sface_variants_reported_honestly(self):
        img = cv2.imread(os.path.join(FIX, "face_texture.png"))
        base = self._feat(img)
        flip = self._cos(base, self._feat(cv2.flip(img, 1)))
        noise = self._cos(base, self._feat(cv2.imread(os.path.join(FIX, "face_noise.png"))))
        blank = self._cos(base, self._feat(cv2.imread(os.path.join(FIX, "face_blank.png"))))
        print(f"\n[honest] SFace cosine: flip={flip:.4f} noise={noise:.4f} blank={blank:.4f}")
        for v in (flip, noise, blank):
            self.assertTrue(-1.0001 <= v <= 1.0001)

    def test_minifasnet_frames_reported_honestly(self):
        for name in ("face_blank.png", "face_noise.png", "face_texture.png"):
            img = cv2.imread(os.path.join(FIX, name))
            probs_sum = np.zeros(3)
            for m in ("MiniFASNetV2.onnx", "MiniFASNetV1SE.onnx"):
                sess = ort.InferenceSession(os.path.join(WEIGHTS, m),
                                            providers=["CPUExecutionProvider"])
                crop = cv2.resize(img, (80, 80)).astype(np.float32) / 255.0
                crop = crop.transpose(2, 0, 1)[None, ...]
                out = sess.run(None, {sess.get_inputs()[0].name: crop})[0][0]
                e = np.exp(out - out.max())
                probs_sum += e / e.sum()
            probs = probs_sum / 2
            print(f"\n[honest] MiniFASNet {name}: probs={np.round(probs, 4).tolist()}")
            self.assertAlmostEqual(float(probs.sum()), 1.0, places=5)


if __name__ == "__main__":
    unittest.main()
