# Zeus VPN 1.2.0.1

- Restored server connectivity on blocked networks with parallel address attempts, updated Firefox TLS, and fallback through the existing Zeus Cloudflare Worker.
- Fixed sign-in failing before CAPTCHA. Sign-in now uses an established VPN where available and preserves its route, cookies and browser identity through CAPTCHA, email codes and OAuth.
- Applied these changes to the shared desktop and mobile engine. Android uses its active tunnel; iOS reaches the PacketTunnel provider through its local proxy.
- Fixed OAuth code exchange and token-refresh recovery, email letter-case correction, and accounts incorrectly marked expired after temporary edge failures.
- Updated Mozilla's server snapshot and fixed cached lists permanently overriding live discovery.
- Kept the existing Worker URL, deployment and credentials unchanged.

Windows server connectivity and account sign-in were confirmed by the user. Automated regression tests cover the multi-step sign-in and iOS provider route with local fixtures. Android and iOS device testing remains outstanding. macOS and iOS remain beta; the iOS IPA is unsigned and requires the user's Apple Developer signing.

## فارسی

- اتصال سرورها و ورود حساب که در ویندوز تأیید شد، در هسته مشترک همه پلتفرم‌ها اعمال شده است.
- مسیر ورود، کوکی و مشخصات مرورگر بین کپچا، کد ایمیل و دریافت توکن حفظ می‌شود؛ ورود هنگام اتصال از تونل فعال عبور می‌کند.
- اندروید از همان هسته استفاده می‌کند و برنامه iOS برای ورود به پروکسی تونل جداگانه خود متصل می‌شود.
- Worker فعلی پروژه و اطلاعات آن تغییر نکرده‌اند.
- تست روی دستگاه واقعی اندروید و iOS هنوز انجام نشده؛ نسخه‌های اپل بتا هستند و فایل iOS بدون امضا است.
