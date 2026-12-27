"""Generate the committed kyc_service test fixtures (Wave 30).

Reproducible: `python gen_fixtures.py` re-renders every fixture byte-for-byte
(deterministic seed; no network, no wall-clock dependence).

Fixtures:
  nin_slip_a.png / nin_slip_b.png  synthetic NIN-slip-style ID documents with
                                   different data (ground truth in *.truth.json)
  cac_doc.pdf                      2-page CAC-incorporation-style PDF with a
                                   shareholders table (reportlab)
  face_blank.png / face_noise.png / face_texture.png
                                   frames for honest MiniFASNet score
                                   reporting (synthetic frames CANNOT prove
                                   spoof detection — we only record numbers)
"""
import json
import math
import os
import random

from PIL import Image, ImageDraw, ImageFont

HERE = os.path.dirname(os.path.abspath(__file__))
FONT_DIRS = ["/usr/share/fonts/truetype/dejavu", "/usr/share/fonts/truetype/liberation2"]


def _font(name, size):
    for d in FONT_DIRS:
        p = os.path.join(d, name)
        if os.path.exists(p):
            return ImageFont.truetype(p, size)
    return ImageFont.load_default()


F_BOLD = _font("DejaVuSans-Bold.ttf", 30)
F_MED = _font("DejaVuSans.ttf", 26)
F_SMALL = _font("DejaVuSans.ttf", 22)
F_MONO = _font("DejaVuSansMono.ttf", 28)

GREEN = (0, 92, 50)       # NIMC green-ish
DARK = (20, 20, 20)


def render_nin_slip(path, truth, header_lines, name, nin, dob, expiry, tracking):
    """Simple NIN-slip-style layout: green header band, fields, guilloche-ish
    background lines so the OCR sees realistic texture."""
    W, H = 1000, 640
    img = Image.new("RGB", (W, H), (252, 252, 248))
    dr = ImageDraw.Draw(img)
    rng = random.Random(42)
    # faint wavy background lines (guilloche flavour)
    for i in range(0, H, 18):
        pts = [(x, i + 6 * math.sin((x + i) / 55.0)) for x in range(0, W + 8, 8)]
        dr.line(pts, fill=(232, 238, 232), width=1)
    # header band
    dr.rectangle([0, 0, W, 120], fill=GREEN)
    y = 14
    for hl in header_lines:
        bb = dr.textbbox((0, 0), hl, font=F_BOLD)
        dr.text(((W - (bb[2] - bb[0])) / 2, y), hl, font=F_BOLD, fill=(255, 255, 255))
        y += 44
    # photo placeholder box
    dr.rectangle([W - 220, 160, W - 40, 400], outline=(120, 120, 120), width=3)
    dr.text((W - 200, 270), "PHOTO", font=F_SMALL, fill=(150, 150, 150))
    # fields
    y = 170
    rows = [
        ("Surname / First Name", name),
        ("NIN", nin),
        ("Date of Birth", dob),
        ("Date of Expiry", expiry),
        ("Tracking ID", tracking),
    ]
    for label, value in rows:
        dr.text((50, y), label, font=F_SMALL, fill=(90, 90, 90))
        dr.text((50, y + 30), value, font=F_MONO if label in ("NIN", "Tracking ID") else F_BOLD,
                fill=DARK)
        y += 92
    dr.rectangle([10, 10, W - 10, H - 10], outline=GREEN, width=4)
    img.save(path)
    with open(path.replace(".png", ".truth.json"), "w") as f:
        json.dump(truth, f, indent=2)


def render_pdf(path):
    from reportlab.lib.pagesizes import A4
    from reportlab.lib import colors
    from reportlab.platypus import (SimpleDocTemplate, Paragraph, Spacer,
                                    Table, TableStyle, PageBreak)
    from reportlab.lib.styles import getSampleStyleSheet
    styles = getSampleStyleSheet()
    doc = SimpleDocTemplate(path, pagesize=A4)
    story = [
        Paragraph("CORPORATE AFFAIRS COMMISSION", styles["Title"]),
        Paragraph("FEDERAL REPUBLIC OF NIGERIA", styles["Heading2"]),
        Spacer(1, 18),
        Paragraph("CERTIFICATE OF INCORPORATION", styles["Heading1"]),
        Spacer(1, 12),
        Paragraph("RC Number: RC 1782345", styles["Normal"]),
        Paragraph("Company Name: ADULAWO AGRO ALLIED SERVICES LIMITED", styles["Normal"]),
        Paragraph("Date of Incorporation: 14/03/2019", styles["Normal"]),
        Spacer(1, 18),
        Paragraph("Registered Shareholders", styles["Heading2"]),
    ]
    data = [["S/N", "Shareholder Name", "Shares Held", "% Holding"],
            ["1", "ADULAWO KIKELOMO GRACE", "400,000", "40.0"],
            ["2", "ADULAWO OLUFEMI JOHN", "350,000", "35.0"],
            ["3", "BALOGUN RASHEED TUNDE", "250,000", "25.0"]]
    t = Table(data, colWidths=[50, 260, 110, 90])
    t.setStyle(TableStyle([
        ("BACKGROUND", (0, 0), (-1, 0), colors.HexColor("#005C32")),
        ("TEXTCOLOR", (0, 0), (-1, 0), colors.white),
        ("GRID", (0, 0), (-1, -1), 1, colors.black),
        ("FONTNAME", (0, 0), (-1, 0), "Helvetica-Bold"),
    ]))
    story += [t, PageBreak(),
              Paragraph("Status Report — Page 2", styles["Heading1"]),
              Paragraph("Company Status: ACTIVE", styles["Normal"]),
              Paragraph("Registered Address: 12 Marina Road, Lagos Island, Lagos", styles["Normal"]),
              Paragraph("Date of Last Annual Return: 22/06/2025", styles["Normal"])]
    doc.build(story)
    with open(path.replace(".pdf", ".truth.json"), "w") as f:
        json.dump({"rc_number": "RC1782345",
                   "company_name": "ADULAWO AGRO ALLIED SERVICES LIMITED",
                   "shareholders": ["ADULAWO KIKELOMO GRACE",
                                    "ADULAWO OLUFEMI JOHN",
                                    "BALOGUN RASHEED TUNDE"],
                   "page2_markers": ["Company Status: ACTIVE",
                                     "12 Marina Road"]}, f, indent=2)


def render_face_frames():
    """Blank / noise / photo-like-texture frames for honest MiniFASNet numbers."""
    W = H = 320
    Image.new("RGB", (W, H), (235, 235, 235)).save(os.path.join(HERE, "face_blank.png"))
    rng = random.Random(7)
    noise = Image.new("RGB", (W, H))
    noise.putdata([(rng.randrange(256), rng.randrange(256), rng.randrange(256))
                   for _ in range(W * H)])
    noise.save(os.path.join(HERE, "face_noise.png"))
    # skin-tone texture with soft blobs — "photo-like" but NOT a face
    img = Image.new("RGB", (W, H), (198, 154, 120))
    dr = ImageDraw.Draw(img)
    rng = random.Random(11)
    for _ in range(60):
        x, y, r = rng.randrange(W), rng.randrange(H), rng.randrange(10, 50)
        shade = rng.randrange(-18, 19)
        dr.ellipse([x - r, y - r, x + r, y + r],
                   fill=(198 + shade, 154 + shade, 120 + shade))
    dr.ellipse([70, 90, 105, 125], fill=(40, 30, 28))    # "eye"-ish dark blobs
    dr.ellipse([215, 90, 250, 125], fill=(40, 30, 28))
    dr.ellipse([120, 220, 200, 245], fill=(140, 80, 70))  # "mouth"-ish
    img.save(os.path.join(HERE, "face_texture.png"))


def main():
    render_nin_slip(
        os.path.join(HERE, "nin_slip_a.png"),
        {"nin": "12345678901", "full_name": "AMARA CHINWE OKAFOR",
         "date_of_birth": "05/01/1992", "expiry_date": "17/11/2032"},
        ["NATIONAL IDENTITY MANAGEMENT COMMISSION", "FEDERAL REPUBLIC OF NIGERIA"],
        "AMARA CHINWE OKAFOR", "12345678901", "05/01/1992", "17/11/2032",
        "TRK-2024-88031")
    render_nin_slip(
        os.path.join(HERE, "nin_slip_b.png"),
        {"nin": "80912746352", "full_name": "EMEKA TUNDE ADEYEMI",
         "date_of_birth": "23/07/1988", "expiry_date": "02/03/2031"},
        ["NATIONAL IDENTITY MANAGEMENT COMMISSION", "FEDERAL REPUBLIC OF NIGERIA"],
        "EMEKA TUNDE ADEYEMI", "80912746352", "23/07/1988", "02/03/2031",
        "TRK-2025-11490")
    render_pdf(os.path.join(HERE, "cac_doc.pdf"))
    render_face_frames()
    print("fixtures generated in", HERE)


if __name__ == "__main__":
    main()
