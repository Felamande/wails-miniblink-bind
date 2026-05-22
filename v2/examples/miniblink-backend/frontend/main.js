(function () {
  const nameInput = document.getElementById("name");
  const checkButton = document.getElementById("check");
  const result = document.getElementById("result");

  function setResult(text) {
    result.textContent = text;
  }

  async function checkBackend() {
    if (!window.go || !window.go.main || !window.go.main.App) {
      setResult("Wails bindings are not ready yet.");
      return;
    }

    try {
      const message = await window.go.main.App.BackendStatus(nameInput.value);
      setResult(message);
    } catch (error) {
      setResult(String(error));
    }
  }

  checkButton.addEventListener("click", checkBackend);
  window.addEventListener("DOMContentLoaded", checkBackend);
})();
